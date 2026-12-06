package gopdf

import (
	"fmt"
	"strings"
)

// PDF/X prepress conformance authoring and checking (ISO 15930 / ISO 32000-1 §14.11.5).

// PDFXConformance identifies a PDF/X standard level.
type PDFXConformance string

const (
	// PDFX1a targets ISO 15930-1 (CMYK/spot only, no transparency, all fonts embedded).
	PDFX1a PDFXConformance = "PDF/X-1a:2001"
	// PDFX3 targets ISO 15930-3 (allows calibrated/ICC colour spaces, no transparency, all fonts embedded).
	PDFX3 PDFXConformance = "PDF/X-3:2002"
	// PDFX4 targets ISO 15930-7 (allows transparency and ICC colour spaces, all fonts embedded).
	PDFX4 PDFXConformance = "PDF/X-4"
	// PDFX6 targets ISO 15930-9 (PDF 2.0 prepress: transparency, ICC, page-level output intents).
	PDFX6 PDFXConformance = "PDF/X-6"
)

// SetPDFX configures the document for PDF/X prepress output.
// outputCondition names the standard printing condition (default "CGATS TR 001").
func (d *Document) SetPDFX(level PDFXConformance, outputCondition string) {
	d.pdfx = level
	if outputCondition == "" {
		outputCondition = "CGATS TR 001"
	}
	d.pdfxCondition = outputCondition
	if level != "" {
		d.wantXMP = true
		if level == PDFX6 {
			d.SetPDF20()
		}
	}
}

func (d *Document) pdfxCheck() error {
	if d.pdfx == "" {
		return nil
	}
	if d.encryptSetup != nil {
		return fmt.Errorf("gopdf: %s documents cannot be encrypted", d.pdfx)
	}
	for _, f := range d.fonts {
		if f == nil || (f.ttf == nil && f.type3 == nil) {
			name := "a standard font"
			if f != nil {
				name = f.Name()
			}
			return fmt.Errorf("gopdf: %s requires all fonts to be embedded (%s is not embedded)", d.pdfx, name)
		}
	}
	if d.pdfx == PDFX1a || d.pdfx == PDFX3 {
		for _, a := range d.alphas {
			if a.fill < 1 || a.stroke < 1 || (a.blend != "" && a.blend != BlendNormal) || a.smaskMode > 0 {
				return fmt.Errorf("gopdf: %s forbids transparency and blend modes", d.pdfx)
			}
		}
		for _, xo := range d.xobjects {
			if xo.group != nil {
				return fmt.Errorf("gopdf: %s forbids transparency groups", d.pdfx)
			}
		}
	}
	// Ensure every page carries a /TrimBox (or /ArtBox) per ISO 15930.
	for _, p := range d.pages {
		if p.trimBox == nil && p.artBox == nil {
			b := Box{0, 0, p.w, p.h}
			p.trimBox = &b
		}
	}
	return nil
}

func (d *Document) buildPDFXOutputIntent() any {
	if d.pdfx == "" {
		return nil
	}
	cond := d.pdfxCondition
	if cond == "" {
		cond = "CGATS TR 001"
	}
	icc := d.outputIntentICC
	n := d.outputIntentN
	if len(icc) == 0 {
		icc = BuildCMYKProfile()
		n = 4
	}
	if n <= 0 {
		n = 4
	}
	profileRef := d.buildDestOutputProfileStream(icc, n)
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{
		"Type":                      Name("OutputIntent"),
		"S":                         Name("GTS_PDFX"),
		"OutputConditionIdentifier": String(textStringBytes(cond)),
		"OutputCondition":           String(textStringBytes(cond)),
		"RegistryName":              String(textStringBytes("http://www.color.org")),
		"Info":                      String(textStringBytes(cond)),
		"DestOutputProfile":         profileRef,
	})
	return ref
}

func pdfxXMP(level PDFXConformance) string {
	if level == "" {
		return ""
	}
	return fmt.Sprintf("   <pdfxid:GTS_PDFXVersion xmlns:pdfxid=\"http://www.npes.org/pdfx/ns/id/\">%s</pdfxid:GTS_PDFXVersion>\n",
		escapeXML(string(level)))
}

// PDFXIssue describes a PDF/X conformance violation found in an existing PDF.
type PDFXIssue struct {
	Rule   string
	Detail string
	Page   int // 0-based page index, or -1 for document-level issues
}

func (i PDFXIssue) String() string {
	if i.Page >= 0 {
		return fmt.Sprintf("page %d: %s (%s)", i.Page+1, i.Rule, i.Detail)
	}
	return fmt.Sprintf("%s (%s)", i.Rule, i.Detail)
}

// CheckPDFX inspects the document against core PDF/X requirements for level.
func (r *Reader) CheckPDFX(level PDFXConformance) []PDFXIssue {
	var out []PDFXIssue
	add := func(page int, rule, detail string) {
		out = append(out, PDFXIssue{Rule: rule, Detail: detail, Page: page})
	}
	if r.IsEncrypted() {
		add(-1, "encryption forbidden", "document is encrypted")
	}

	if level == PDFX6 && r.Version() != "2.0" {
		add(-1, "PDF/X-6 requires PDF 2.0", fmt.Sprintf("file version is %q", r.Version()))
	}

	// Check /OutputIntents for /S /GTS_PDFX (catalog or, in PDF/X-6, page-level).
	hasPDFXIntent := false
	hasPDFXProfile := false
	checkIntents := func(arr Array) {
		for _, item := range arr {
			if d, ok := r.resolve(item).(Dict); ok && r.resolve(d["S"]) == Name("GTS_PDFX") {
				hasPDFXIntent = true
				if _, ok := r.resolve(d["DestOutputProfile"]).(*rawStream); ok {
					hasPDFXProfile = true
				}
			}
		}
	}
	if cat := r.Catalog(); cat != nil {
		if arr, ok := r.resolve(cat["OutputIntents"]).(Array); ok {
			checkIntents(arr)
		}
	}
	if !hasPDFXIntent && level == PDFX6 {
		for i := range r.pages {
			if arr, ok := r.resolve(r.pages[i].dict["OutputIntents"]).(Array); ok {
				checkIntents(arr)
			}
			if hasPDFXIntent {
				break
			}
		}
	}
	if !hasPDFXIntent {
		add(-1, "missing GTS_PDFX OutputIntent", "catalog /OutputIntents lacks an entry with /S /GTS_PDFX")
	} else if !hasPDFXProfile {
		add(-1, "missing /DestOutputProfile", "GTS_PDFX OutputIntent lacks an embedded ICC profile stream")
	}

	// Check /Info for /GTS_PDFXVersion and /Trapped (in PDF/X-6, XMP suffices).
	infoDict, _ := r.resolve(r.trailer["Info"]).(Dict)
	hasVer := false
	if infoDict != nil {
		if s, ok := r.resolve(infoDict["GTS_PDFXVersion"]).(String); ok && strings.TrimSpace(decodeTextString(s)) != "" {
			hasVer = true
		}
		if level != PDFX6 {
			if tr, ok := r.resolve(infoDict["Trapped"]).(Name); !ok || (tr != "True" && tr != "False") {
				add(-1, "missing /Trapped key", "/Info /Trapped must be /True or /False")
			}
		}
	} else if level != PDFX6 {
		add(-1, "missing /Info dictionary", "no /Info dictionary for /GTS_PDFXVersion and /Trapped")
	}
	if !hasVer && !strings.Contains(string(r.XMP().Raw), "GTS_PDFXVersion") {
		add(-1, "missing GTS_PDFXVersion", "neither /Info nor XMP declares GTS_PDFXVersion")
	}

	// Per-page checks: TrimBox/ArtBox, BleedBox nesting, filters, embedded fonts,
	// and (for PDF/X-1a/3) no transparency / no RGB in PDF/X-1a.
	noTrans := level == PDFX1a || level == PDFX3
	for i := range r.pages {
		pd := r.pages[i].dict
		if pd["TrimBox"] == nil && pd["ArtBox"] == nil {
			add(i, "missing TrimBox/ArtBox", "page must declare /TrimBox or /ArtBox")
		}
		if pd["TrimBox"] != nil && pd["ArtBox"] != nil {
			add(i, "TrimBox and ArtBox are mutually exclusive", "ISO 15930 forbids declaring both /TrimBox and /ArtBox on the same page")
		}
		if bleed := floatArray(r, pd["BleedBox"]); len(bleed) == 4 {
			mb := r.pages[i].mediaBox
			if bleed[0] < mb[0]-0.5 || bleed[1] < mb[1]-0.5 || bleed[2] > mb[2]+0.5 || bleed[3] > mb[3]+0.5 {
				add(i, "BleedBox exceeds MediaBox", "page /BleedBox must lie inside /MediaBox")
			}
		}
		res, _ := r.resolve(r.pages[i].resources).(Dict)
		if fonts, ok := r.resolve(res["Font"]).(Dict); ok {
			for k, fv := range fonts {
				fd, ok := r.resolve(fv).(Dict)
				if !ok {
					continue
				}
				if sub, _ := r.resolve(fd["Subtype"]).(Name); sub == "Type3" {
					continue
				}
				if !r.fontIsEmbedded(fd) {
					add(i, "unembedded font", fmt.Sprintf("font /%s is not embedded", k))
				}
			}
		}
		checkXFilters := func(stm *rawStream, where string) {
			if stm == nil {
				return
			}
			for _, f := range streamFilterNames(r, stm.dict["Filter"]) {
				if f == "Crypt" || (noTrans && (f == "LZWDecode" || f == "JPXDecode" || f == "JBIG2Decode")) {
					add(i, fmt.Sprintf("filter /%s forbidden in %s", f, level), where)
				}
			}
		}
		for _, stm := range r.pageContentStreams(i) {
			checkXFilters(stm, "page content")
		}
		if xos, ok := r.resolve(res["XObject"]).(Dict); ok {
			for k, xv := range xos {
				stm, ok := r.resolve(xv).(*rawStream)
				if !ok {
					continue
				}
				checkXFilters(stm, fmt.Sprintf("XObject /%s", k))
				if level == PDFX1a {
					cs := r.resolve(stm.dict["ColorSpace"])
					if cs == Name("DeviceRGB") {
						add(i, "RGB forbidden in PDF/X-1a", fmt.Sprintf("XObject /%s uses /DeviceRGB", k))
					} else if arr, ok := cs.(Array); ok && len(arr) > 0 {
						if fam, ok := r.resolve(arr[0]).(Name); ok && (fam == "CalRGB" || fam == "Lab" || fam == "ICCBased") {
							add(i, fmt.Sprintf("%s forbidden in PDF/X-1a", fam), fmt.Sprintf("XObject /%s uses /%s", k, fam))
						}
					}
				}
			}
		}
		if noTrans {
			if grp, ok := r.resolve(pd["Group"]).(Dict); ok && r.resolve(grp["S"]) == Name("Transparency") {
				add(i, fmt.Sprintf("transparency forbidden in %s", level), "page declares a transparency /Group")
			}
			if egs, ok := r.resolve(res["ExtGState"]).(Dict); ok {
				for k, gv := range egs {
					gd, ok := r.resolve(gv).(Dict)
					if !ok {
						continue
					}
					if ca, ok := toFloat(r.resolve(gd["ca"])); ok && ca < 1 {
						add(i, fmt.Sprintf("transparency forbidden in %s", level), fmt.Sprintf("ExtGState /%s sets ca=%g", k, ca))
					}
					if CA, ok := toFloat(r.resolve(gd["CA"])); ok && CA < 1 {
						add(i, fmt.Sprintf("transparency forbidden in %s", level), fmt.Sprintf("ExtGState /%s sets CA=%g", k, CA))
					}
					if bm, ok := r.resolve(gd["BM"]).(Name); ok && bm != "Normal" && bm != "Compatible" {
						add(i, fmt.Sprintf("blend mode forbidden in %s", level), fmt.Sprintf("ExtGState /%s sets BM=/%s", k, bm))
					}
					if sm, has := gd["SMask"]; has {
						if n, ok := r.resolve(sm).(Name); !ok || n != "None" {
							add(i, fmt.Sprintf("soft mask forbidden in %s", level), fmt.Sprintf("ExtGState /%s carries /SMask", k))
						}
					}
				}
			}
		}
	}
	return out
}

// --- ISO 16612-2 / ISO 16612-3 PDF/VT Variable & Transactional Printing ---

// PDFVTConformance identifies an ISO 16612 PDF/VT conformance level.
type PDFVTConformance string

const (
	// PDFVT1 targets ISO 16612-2 PDF/VT-1 (built on PDF/X-4).
	PDFVT1 PDFVTConformance = "PDF/VT-1"
	// PDFVT2 targets ISO 16612-2 PDF/VT-2 (built on PDF/X-4p/5g).
	PDFVT2 PDFVTConformance = "PDF/VT-2"
	// PDFVT3 targets ISO 16612-3 PDF/VT-3 (built on PDF/X-6 / PDF 2.0).
	PDFVT3 PDFVTConformance = "PDF/VT-3"
)

// SetPDFVT configures the document for ISO 16612 PDF/VT variable/transactional
// printing, automatically enabling the corresponding PDF/X base profile
// (PDF/X-4 for PDF/VT-1/2, PDF/X-6 for PDF/VT-3) and XMP pdfvtid identification.
func (d *Document) SetPDFVT(level PDFVTConformance, outputCondition string) {
	d.pdfvt = level
	if level == "" {
		return
	}
	baseX := PDFX4
	if level == PDFVT3 {
		baseX = PDFX6
	}
	d.SetPDFX(baseX, outputCondition)
}

func pdfvtXMP(level PDFVTConformance) string {
	if level == "" {
		return ""
	}
	return fmt.Sprintf("   <pdfvtid:GTS_PDFVTVersion xmlns:pdfvtid=\"http://www.npes.org/pdfvt/ns/id/\">%s</pdfvtid:GTS_PDFVTVersion>\n",
		escapeXML(string(level)))
}

// CheckPDFVT validates the document against ISO 16612 PDF/VT requirements
// (base PDF/X conformance, GTS_PDFVTVersion in /Info or XMP, and /DPartRoot
// document parts hierarchy with /RecordLevel / /DPM metadata).
func (r *Reader) CheckPDFVT(level PDFVTConformance) []PDFXIssue {
	baseX := PDFX4
	if level == PDFVT3 {
		baseX = PDFX6
	}
	out := r.CheckPDFX(baseX)
	add := func(page int, rule, detail string) {
		out = append(out, PDFXIssue{Page: page, Rule: rule, Detail: detail})
	}
	infoDict, _ := r.resolve(r.trailer["Info"]).(Dict)
	hasVTVer := false
	if infoDict != nil {
		if s, ok := r.resolve(infoDict["GTS_PDFVTVersion"]).(String); ok && strings.TrimSpace(decodeTextString(s)) != "" {
			hasVTVer = true
		}
	}
	if !hasVTVer && strings.TrimSpace(r.XMP().PDFVTVersion) == "" {
		add(-1, "missing GTS_PDFVTVersion", "neither /Info nor XMP declares GTS_PDFVTVersion")
	}
	if cat := r.Catalog(); cat == nil || cat["DPartRoot"] == nil {
		add(-1, "missing /DPartRoot", "ISO 16612 PDF/VT requires Catalog /DPartRoot document parts hierarchy")
	} else if len(r.DParts()) == 0 {
		add(-1, "empty /DPartRoot", "PDF/VT /DPartRoot has no DPart records")
	}
	return out
}
