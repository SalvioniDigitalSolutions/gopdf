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
	if d.pdfvt != "" && len(d.dparts) == 0 {
		return fmt.Errorf("gopdf: %s requires Document Parts (call SetDParts)", d.pdfvt)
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
		for _, img := range d.images {
			if img != nil && len(img.smask) > 0 {
				return fmt.Errorf("gopdf: %s forbids image transparency (/SMask)", d.pdfx)
			}
		}
	}
	// Ensure every page carries a /TrimBox (or /ArtBox) and never both per ISO 15930.
	for i, p := range d.pages {
		if p.trimBox != nil && p.artBox != nil {
			return fmt.Errorf("gopdf: %s page %d cannot declare both TrimBox and ArtBox", d.pdfx, i+1)
		}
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

func pdfxVersionSatisfies(declared string, want PDFXConformance) bool {
	d := strings.TrimSpace(declared)
	if d == "" {
		return false
	}
	switch want {
	case PDFX1a:
		return strings.HasPrefix(d, "PDF/X-1a")
	case PDFX3:
		return strings.HasPrefix(d, "PDF/X-3") || strings.HasPrefix(d, "PDF/X-1a")
	case PDFX4:
		return strings.HasPrefix(d, "PDF/X-4") || strings.HasPrefix(d, "PDF/X-3") || strings.HasPrefix(d, "PDF/X-1a")
	case PDFX6:
		return strings.HasPrefix(d, "PDF/X-6")
	default:
		return d == string(want)
	}
}

func pdfvtVersionMatches(declared string, want PDFVTConformance) bool {
	d := strings.TrimSpace(declared)
	if d == "" {
		return false
	}
	w := string(want)
	return d == w || strings.HasPrefix(d, w+":")
}

func pdfx1aForbiddenColorSpace(r *Reader, v any, depth int) string {
	if depth > 8 || v == nil {
		return ""
	}
	switch cs := r.resolve(v).(type) {
	case Name:
		switch cs {
		case "DeviceRGB", "RGB", "CalRGB", "CalGray", "Lab":
			return string(cs)
		}
	case Array:
		if len(cs) == 0 {
			return ""
		}
		fam, _ := r.resolve(cs[0]).(Name)
		switch fam {
		case "DeviceRGB", "RGB", "CalRGB", "CalGray", "Lab", "ICCBased":
			return string(fam)
		case "Indexed", "I":
			if len(cs) >= 2 {
				if bad := pdfx1aForbiddenColorSpace(r, cs[1], depth+1); bad != "" {
					return fmt.Sprintf("Indexed(%s)", bad)
				}
			}
		case "Separation", "DeviceN":
			if len(cs) >= 3 {
				if bad := pdfx1aForbiddenColorSpace(r, cs[2], depth+1); bad != "" {
					return fmt.Sprintf("%s(%s)", fam, bad)
				}
			}
		case "Pattern":
			if len(cs) >= 2 {
				if bad := pdfx1aForbiddenColorSpace(r, cs[1], depth+1); bad != "" {
					return fmt.Sprintf("Pattern(%s)", bad)
				}
			}
		}
	}
	return ""
}

func normalizeRectCorners(b [4]float64) [4]float64 {
	if b[0] > b[2] {
		b[0], b[2] = b[2], b[0]
	}
	if b[1] > b[3] {
		b[1], b[3] = b[3], b[1]
	}
	return b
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

	// Check /OutputIntents for /S /GTS_PDFX (catalog or, in PDF/X-6, every page).
	checkIntentsArr := func(arr Array) (hasIntent, hasProfile bool) {
		for _, item := range arr {
			if d, ok := r.resolve(item).(Dict); ok && r.resolve(d["S"]) == Name("GTS_PDFX") {
				hasIntent = true
				if _, ok := r.resolve(d["DestOutputProfile"]).(*rawStream); ok {
					hasProfile = true
				}
			}
		}
		return hasIntent, hasProfile
	}
	catHasIntent, catHasProfile := false, false
	if cat := r.Catalog(); cat != nil {
		if arr, ok := r.resolve(cat["OutputIntents"]).(Array); ok {
			catHasIntent, catHasProfile = checkIntentsArr(arr)
		}
	}
	if catHasIntent {
		if !catHasProfile {
			add(-1, "missing /DestOutputProfile", "GTS_PDFX OutputIntent lacks an embedded ICC profile stream")
		}
	} else if level == PDFX6 && len(r.pages) > 0 {
		// ISO 15930-9 §6.2.2: when the catalog lacks a GTS_PDFX OutputIntent,
		// every page must declare its own GTS_PDFX OutputIntent with /DestOutputProfile.
		for i := range r.pages {
			var pIntent, pProfile bool
			if arr, ok := r.resolve(r.pages[i].dict["OutputIntents"]).(Array); ok {
				pIntent, pProfile = checkIntentsArr(arr)
			}
			if !pIntent {
				add(i, "missing GTS_PDFX OutputIntent", "page lacks a GTS_PDFX OutputIntent and catalog has none")
			} else if !pProfile {
				add(i, "missing /DestOutputProfile", "page GTS_PDFX OutputIntent lacks an embedded ICC profile stream")
			}
		}
	} else {
		add(-1, "missing GTS_PDFX OutputIntent", "catalog /OutputIntents lacks an entry with /S /GTS_PDFX")
	}

	// Check /Info and XMP for GTS_PDFXVersion and /Trapped (in PDF/X-6, XMP suffices).
	infoDict, _ := r.resolve(r.trailer["Info"]).(Dict)
	infoVer := ""
	if infoDict != nil {
		if s, ok := r.resolve(infoDict["GTS_PDFXVersion"]).(String); ok {
			infoVer = strings.TrimSpace(decodeTextString(s))
		}
		if level != PDFX6 {
			if tr, ok := r.resolve(infoDict["Trapped"]).(Name); !ok || (tr != "True" && tr != "False") {
				add(-1, "missing /Trapped key", "/Info /Trapped must be /True or /False")
			}
		}
	} else if level != PDFX6 {
		add(-1, "missing /Info dictionary", "no /Info dictionary for /GTS_PDFXVersion and /Trapped")
	}
	xmpVer := strings.TrimSpace(r.XMP().PDFXVersion)
	if infoVer == "" && xmpVer == "" {
		add(-1, "missing GTS_PDFXVersion", "neither /Info nor XMP declares GTS_PDFXVersion")
	} else {
		if infoVer != "" && !pdfxVersionSatisfies(infoVer, level) {
			add(-1, "GTS_PDFXVersion mismatch", fmt.Sprintf("/Info GTS_PDFXVersion %q does not satisfy %s", infoVer, level))
		}
		if xmpVer != "" && !pdfxVersionSatisfies(xmpVer, level) {
			add(-1, "GTS_PDFXVersion mismatch", fmt.Sprintf("XMP pdfxid:GTS_PDFXVersion %q does not satisfy %s", xmpVer, level))
		}
		if infoVer != "" && xmpVer != "" && infoVer != xmpVer {
			add(-1, "GTS_PDFXVersion mismatch", fmt.Sprintf("/Info GTS_PDFXVersion %q disagrees with XMP %q", infoVer, xmpVer))
		}
	}

	// Per-page checks: TrimBox/ArtBox, BleedBox nesting, filters, embedded fonts,
	// Form XObject sub-resources, and (for PDF/X-1a/3) no transparency / no RGB or calibrated CS in PDF/X-1a.
	noTrans := level == PDFX1a || level == PDFX3
	var checkScope func(page int, res Dict, streams []*rawStream, scope string, visited map[*rawStream]bool, depth int)
	checkScope = func(page int, res Dict, streams []*rawStream, scope string, visited map[*rawStream]bool, depth int) {
		if depth > 16 {
			return
		}
		checkXFilters := func(stm *rawStream, where string) {
			if stm == nil {
				return
			}
			for _, f := range streamFilterNames(r, stm.dict["Filter"]) {
				if f == "Crypt" || (noTrans && (f == "LZWDecode" || f == "JPXDecode" || f == "JBIG2Decode")) {
					add(page, fmt.Sprintf("filter /%s forbidden in %s", f, level), where)
				}
			}
		}
		for _, stm := range streams {
			checkXFilters(stm, scope)
		}
		if level == PDFX1a {
			foundRGBOp := false
			for _, stm := range streams {
				if stm == nil || foundRGBOp {
					continue
				}
				data, err := r.decodeStream(stm.dict, stm.data)
				if err != nil || len(data) == 0 {
					continue
				}
				tokens := tokenizeContent(data)
				var prevName Name
				lastOp := -1
				for ti, tok := range tokens {
					if op, isOp := tok.val.(opKeyword); isOp {
						operands := tokens[lastOp+1 : ti]
						lastOp = ti
						switch op {
						case "ID":
							// An inline image names its space with /CS (or
							// /ColorSpace), abbreviated or not.
							for j := 0; j+1 < len(operands); j++ {
								if k, ok := operands[j].val.(Name); !ok || (k != "CS" && k != "ColorSpace") {
									continue
								}
								csv := operands[j+1].val
								if n, ok := csv.(Name); ok && res != nil {
									if spaces, ok := r.resolve(res["ColorSpace"]).(Dict); ok && spaces[n] != nil {
										csv = spaces[n]
									}
								}
								if bad := pdfx1aForbiddenColorSpace(r, csv, 0); bad != "" {
									rule := fmt.Sprintf("%s forbidden in PDF/X-1a", bad)
									if bad == "DeviceRGB" || bad == "RGB" {
										rule = "RGB forbidden in PDF/X-1a"
									}
									add(page, rule, fmt.Sprintf("%s has an inline image in %s", scope, bad))
									foundRGBOp = true
								}
								break
							}
						case "rg", "RG":
							add(page, "RGB forbidden in PDF/X-1a", fmt.Sprintf("%s uses DeviceRGB operator %s", scope, op))
							foundRGBOp = true
						case "cs", "CS":
							if prevName == "DeviceRGB" || prevName == "RGB" {
								add(page, "RGB forbidden in PDF/X-1a", fmt.Sprintf("%s selects /%s", scope, prevName))
								foundRGBOp = true
							}
						}
						if foundRGBOp {
							break
						}
						prevName = ""
					} else if n, ok := tok.val.(Name); ok {
						prevName = n
					}
				}
			}
		}
		if res == nil {
			return
		}
		if fonts, ok := r.resolve(res["Font"]).(Dict); ok {
			for _, k := range sortedKeys(fonts) {
				fd, ok := r.resolve(fonts[k]).(Dict)
				if !ok {
					continue
				}
				if sub, _ := r.resolve(fd["Subtype"]).(Name); sub == "Type3" {
					continue
				}
				if !r.fontIsEmbedded(fd) {
					add(page, "unembedded font", fmt.Sprintf("font /%s in %s is not embedded", k, scope))
				}
			}
		}
		if level == PDFX1a {
			if csDict, ok := r.resolve(res["ColorSpace"]).(Dict); ok {
				for _, k := range sortedKeys(csDict) {
					if bad := pdfx1aForbiddenColorSpace(r, csDict[k], 0); bad != "" {
						add(page, fmt.Sprintf("%s forbidden in PDF/X-1a", bad), fmt.Sprintf("ColorSpace /%s in %s uses %s", k, scope, bad))
					}
				}
			}
			if shDict, ok := r.resolve(res["Shading"]).(Dict); ok {
				for _, k := range sortedKeys(shDict) {
					var sd Dict
					switch sv := r.resolve(shDict[k]).(type) {
					case Dict:
						sd = sv
					case *rawStream:
						sd = sv.dict
					}
					if sd != nil {
						if bad := pdfx1aForbiddenColorSpace(r, sd["ColorSpace"], 0); bad != "" {
							add(page, fmt.Sprintf("%s forbidden in PDF/X-1a", bad), fmt.Sprintf("Shading /%s in %s uses %s", k, scope, bad))
						}
					}
				}
			}
		}
		if noTrans {
			if egs, ok := r.resolve(res["ExtGState"]).(Dict); ok {
				for _, k := range sortedKeys(egs) {
					gd, ok := r.resolve(egs[k]).(Dict)
					if !ok {
						continue
					}
					if ca, ok := toFloat(r.resolve(gd["ca"])); ok && ca < 1 {
						add(page, fmt.Sprintf("transparency forbidden in %s", level), fmt.Sprintf("ExtGState /%s in %s sets ca=%g", k, scope, ca))
					}
					if CA, ok := toFloat(r.resolve(gd["CA"])); ok && CA < 1 {
						add(page, fmt.Sprintf("transparency forbidden in %s", level), fmt.Sprintf("ExtGState /%s in %s sets CA=%g", k, scope, CA))
					}
					switch bm := r.resolve(gd["BM"]).(type) {
					case Name:
						if bm != "Normal" && bm != "Compatible" {
							add(page, fmt.Sprintf("blend mode forbidden in %s", level), fmt.Sprintf("ExtGState /%s in %s sets BM=/%s", k, scope, bm))
						}
					case Array:
						for _, item := range bm {
							if n, ok := r.resolve(item).(Name); ok && n != "Normal" && n != "Compatible" {
								add(page, fmt.Sprintf("blend mode forbidden in %s", level), fmt.Sprintf("ExtGState /%s in %s sets BM=/%s", k, scope, n))
								break
							}
						}
					}
					if sm, has := gd["SMask"]; has {
						if n, ok := r.resolve(sm).(Name); !ok || n != "None" {
							add(page, fmt.Sprintf("soft mask forbidden in %s", level), fmt.Sprintf("ExtGState /%s in %s carries /SMask", k, scope))
						}
					}
				}
			}
		}
		if xos, ok := r.resolve(res["XObject"]).(Dict); ok {
			for _, k := range sortedKeys(xos) {
				stm, ok := r.resolve(xos[k]).(*rawStream)
				if !ok {
					continue
				}
				xoLabel := fmt.Sprintf("XObject /%s", k)
				checkXFilters(stm, xoLabel)
				if noTrans {
					if sm := stm.dict["SMask"]; sm != nil {
						if n, ok := r.resolve(sm).(Name); !ok || n != "None" {
							add(page, fmt.Sprintf("transparency forbidden in %s", level), fmt.Sprintf("%s carries /SMask", xoLabel))
						}
					}
					if grp, ok := r.resolve(stm.dict["Group"]).(Dict); ok && r.resolve(grp["S"]) == Name("Transparency") {
						add(page, fmt.Sprintf("transparency forbidden in %s", level), fmt.Sprintf("%s has transparency /Group", xoLabel))
					}
				}
				sub, _ := r.resolve(stm.dict["Subtype"]).(Name)
				if level == PDFX1a && sub != "Form" {
					if bad := pdfx1aForbiddenColorSpace(r, stm.dict["ColorSpace"], 0); bad != "" {
						if bad == "DeviceRGB" || bad == "RGB" {
							add(page, "RGB forbidden in PDF/X-1a", fmt.Sprintf("%s uses /%s", xoLabel, bad))
						} else {
							add(page, fmt.Sprintf("%s forbidden in PDF/X-1a", bad), fmt.Sprintf("%s uses %s", xoLabel, bad))
						}
					}
				}
				if sub == "Form" && !visited[stm] {
					visited[stm] = true
					formRes, _ := r.resolve(stm.dict["Resources"]).(Dict)
					checkScope(page, formRes, []*rawStream{stm}, fmt.Sprintf("Form %s", xoLabel), visited, depth+1)
				}
			}
		}
		// A tiling pattern's cell is page content drawn with its own
		// resources, so it is held to the same rules as a form.
		if pats, ok := r.resolve(res["Pattern"]).(Dict); ok {
			for _, k := range sortedKeys(pats) {
				stm, ok := r.resolve(pats[k]).(*rawStream)
				if !ok || visited[stm] {
					continue
				}
				visited[stm] = true
				patRes, _ := r.resolve(stm.dict["Resources"]).(Dict)
				checkScope(page, patRes, []*rawStream{stm}, fmt.Sprintf("Pattern /%s", k), visited, depth+1)
			}
		}
	}

	for i := range r.pages {
		pd := r.pages[i].dict
		if pd["TrimBox"] == nil && pd["ArtBox"] == nil {
			add(i, "missing TrimBox/ArtBox", "page must declare /TrimBox or /ArtBox")
		}
		if pd["TrimBox"] != nil && pd["ArtBox"] != nil {
			add(i, "TrimBox and ArtBox are mutually exclusive", "ISO 15930 forbids declaring both /TrimBox and /ArtBox on the same page")
		}
		// ISO 15930: the TrimBox or ArtBox lies inside the BleedBox, when
		// there is one, and the BleedBox inside the MediaBox.
		mb := normalizeRectCorners(r.pages[i].mediaBox)
		outer, outerName := mb, "MediaBox"
		if bleed := floatArray(r, pd["BleedBox"]); len(bleed) == 4 {
			nb := normalizeRectCorners([4]float64{bleed[0], bleed[1], bleed[2], bleed[3]})
			if nb[0] < mb[0]-0.5 || nb[1] < mb[1]-0.5 || nb[2] > mb[2]+0.5 || nb[3] > mb[3]+0.5 {
				add(i, "BleedBox exceeds MediaBox", "page /BleedBox must lie inside /MediaBox")
			}
			outer, outerName = nb, "BleedBox"
		}
		for _, key := range []Name{"TrimBox", "ArtBox"} {
			if box := floatArray(r, pd[key]); len(box) == 4 {
				nb := normalizeRectCorners([4]float64{box[0], box[1], box[2], box[3]})
				if nb[0] < outer[0]-0.5 || nb[1] < outer[1]-0.5 || nb[2] > outer[2]+0.5 || nb[3] > outer[3]+0.5 {
					add(i, fmt.Sprintf("%s exceeds %s", key, outerName), fmt.Sprintf("page /%s must lie inside /%s", key, outerName))
				}
			}
		}
		if noTrans {
			if grp, ok := r.resolve(pd["Group"]).(Dict); ok && r.resolve(grp["S"]) == Name("Transparency") {
				add(i, fmt.Sprintf("transparency forbidden in %s", level), "page declares a transparency /Group")
			}
		}
		res, _ := r.resolve(r.pages[i].resources).(Dict)
		visited := make(map[*rawStream]bool)
		checkScope(i, res, r.pageContentStreams(i), "page content", visited, 0)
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
	infoVT := ""
	if infoDict != nil {
		if s, ok := r.resolve(infoDict["GTS_PDFVTVersion"]).(String); ok {
			infoVT = strings.TrimSpace(decodeTextString(s))
		}
	}
	xmpVT := strings.TrimSpace(r.XMP().PDFVTVersion)
	if infoVT == "" && xmpVT == "" {
		add(-1, "missing GTS_PDFVTVersion", "neither /Info nor XMP declares GTS_PDFVTVersion")
	} else {
		if infoVT != "" && !pdfvtVersionMatches(infoVT, level) {
			add(-1, "GTS_PDFVTVersion mismatch", fmt.Sprintf("/Info GTS_PDFVTVersion %q does not match %s", infoVT, level))
		}
		if xmpVT != "" && !pdfvtVersionMatches(xmpVT, level) {
			add(-1, "GTS_PDFVTVersion mismatch", fmt.Sprintf("XMP pdfvtid:GTS_PDFVTVersion %q does not match %s", xmpVT, level))
		}
		if infoVT != "" && xmpVT != "" && infoVT != xmpVT {
			add(-1, "GTS_PDFVTVersion mismatch", fmt.Sprintf("/Info GTS_PDFVTVersion %q disagrees with XMP %q", infoVT, xmpVT))
		}
	}
	if cat := r.Catalog(); cat == nil || cat["DPartRoot"] == nil {
		add(-1, "missing /DPartRoot", "ISO 16612 PDF/VT requires Catalog /DPartRoot document parts hierarchy")
	} else if len(r.DParts()) == 0 {
		add(-1, "empty /DPartRoot", "PDF/VT /DPartRoot has no DPart records")
	}
	return out
}
