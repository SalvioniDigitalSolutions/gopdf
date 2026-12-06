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
	// PDFX4 targets ISO 15930-7 (allows transparency and ICC colour spaces, all fonts embedded).
	PDFX4 PDFXConformance = "PDF/X-4"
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
	if d.pdfx == PDFX1a {
		for _, a := range d.alphas {
			if a.fill < 1 || a.stroke < 1 || (a.blend != "" && a.blend != BlendNormal) {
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
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{
		"Type":                      Name("OutputIntent"),
		"S":                         Name("GTS_PDFX"),
		"OutputConditionIdentifier": String(textStringBytes(cond)),
		"OutputCondition":           String(textStringBytes(cond)),
		"RegistryName":              String(textStringBytes("http://www.color.org")),
		"Info":                      String(textStringBytes(cond)),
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

	// Check /OutputIntents for /S /GTS_PDFX.
	hasPDFXIntent := false
	if cat := r.Catalog(); cat != nil {
		if arr, ok := r.resolve(cat["OutputIntents"]).(Array); ok {
			for _, item := range arr {
				if d, ok := r.resolve(item).(Dict); ok && r.resolve(d["S"]) == Name("GTS_PDFX") {
					hasPDFXIntent = true
					break
				}
			}
		}
	}
	if !hasPDFXIntent {
		add(-1, "missing GTS_PDFX OutputIntent", "catalog /OutputIntents lacks an entry with /S /GTS_PDFX")
	}

	// Check /Info for /GTS_PDFXVersion and /Trapped.
	infoDict, _ := r.resolve(r.trailer["Info"]).(Dict)
	hasVer := false
	if infoDict != nil {
		if s, ok := r.resolve(infoDict["GTS_PDFXVersion"]).(String); ok && strings.TrimSpace(decodeTextString(s)) != "" {
			hasVer = true
		}
		if tr, ok := r.resolve(infoDict["Trapped"]).(Name); !ok || (tr != "True" && tr != "False") {
			add(-1, "missing /Trapped key", "/Info /Trapped must be /True or /False")
		}
	} else {
		add(-1, "missing /Info dictionary", "no /Info dictionary for /GTS_PDFXVersion and /Trapped")
	}
	if !hasVer && !strings.Contains(string(r.XMP().Raw), "GTS_PDFXVersion") {
		add(-1, "missing GTS_PDFXVersion", "neither /Info nor XMP declares GTS_PDFXVersion")
	}

	// Per-page checks: TrimBox/ArtBox, embedded fonts, and (for PDF/X-1a) no transparency.
	for i := range r.pages {
		pd := r.pages[i].dict
		if pd["TrimBox"] == nil && pd["ArtBox"] == nil {
			add(i, "missing TrimBox/ArtBox", "page must declare /TrimBox or /ArtBox")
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
		if level == PDFX1a {
			if grp, ok := r.resolve(pd["Group"]).(Dict); ok && r.resolve(grp["S"]) == Name("Transparency") {
				add(i, "transparency forbidden in PDF/X-1a", "page declares a transparency /Group")
			}
			if egs, ok := r.resolve(res["ExtGState"]).(Dict); ok {
				for k, gv := range egs {
					gd, ok := r.resolve(gv).(Dict)
					if !ok {
						continue
					}
					if ca, ok := toFloat(r.resolve(gd["ca"])); ok && ca < 1 {
						add(i, "transparency forbidden in PDF/X-1a", fmt.Sprintf("ExtGState /%s sets ca=%g", k, ca))
					}
					if CA, ok := toFloat(r.resolve(gd["CA"])); ok && CA < 1 {
						add(i, "transparency forbidden in PDF/X-1a", fmt.Sprintf("ExtGState /%s sets CA=%g", k, CA))
					}
					if bm, ok := r.resolve(gd["BM"]).(Name); ok && bm != "Normal" && bm != "Compatible" {
						add(i, "blend mode forbidden in PDF/X-1a", fmt.Sprintf("ExtGState /%s sets BM=/%s", k, bm))
					}
					if sm, has := gd["SMask"]; has {
						if n, ok := r.resolve(sm).(Name); !ok || n != "None" {
							add(i, "soft mask forbidden in PDF/X-1a", fmt.Sprintf("ExtGState /%s carries /SMask", k))
						}
					}
				}
			}
		}
	}
	return out
}
