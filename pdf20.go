package gopdf

import "fmt"

// PDF 2.0 (ISO 32000-2) additions:
// - Opt-in PDF 2.0 header and UTF-8 text string writing (§7.9.2.2)
// - Associated Files (/AF and /AFRelationship) on catalog and pages (§14.13)
// - Page-level /OutputIntents (§14.11.5)
// - Document Parts (/DPartRoot and /DPart, §14.12)
// - Structure element namespaces (/Namespaces and /NS, §14.7.4)

// SetPDF20 opts the document into PDF 2.0 output: writes a %PDF-2.0 header
// and encodes non-ASCII text strings using PDF 2.0 UTF-8 with BOM instead of
// UTF-16BE.
func (d *Document) SetPDF20() {
	d.pdfVersion = "2.0"
	d.UseUTF8Strings = true
}

// AddNamespace registers a PDF 2.0 structure namespace URI (for example
// "http://iso.org/pdf2/ssn") in /StructTreeRoot /Namespaces.
func (d *Document) AddNamespace(uri string) {
	if uri == "" {
		return
	}
	d.namespaces = append(d.namespaces, uri)
}

// --- Associated Files (/AF & /AFRelationship, ISO 32000-2 §14.13) ---

// AFRelationship classifies how an associated file relates to its parent PDF
// object (ISO 32000-2 Table 44).
type AFRelationship string

const (
	AFSource           AFRelationship = "Source"
	AFData             AFRelationship = "Data"
	AFAlternative      AFRelationship = "Alternative"
	AFSupplement       AFRelationship = "Supplement"
	AFEncryptedPayload AFRelationship = "EncryptedPayload"
	AFFormData         AFRelationship = "FormData"
	AFSchema           AFRelationship = "Schema"
	AFUnspecified      AFRelationship = "Unspecified"
)

// AssociatedFile describes a file specification referenced by a catalog or
// page /AF array.
type AssociatedFile struct {
	Attachment
	Relationship AFRelationship
}

type pendingAssociated struct {
	name             string
	data             []byte
	mimeType         string
	relationship     AFRelationship
	description      string
	encryptedPayload *EncryptedPayloadInfo
}

// AttachAssociated embeds a file and registers it in the catalog's /AF array
// with /AFRelationship (and also in /Names /EmbeddedFiles so standard viewers
// list it).
func (d *Document) AttachAssociated(name string, data []byte, mimeType string, rel AFRelationship, desc string) {
	if rel == "" {
		rel = AFUnspecified
	}
	d.associatedFiles = append(d.associatedFiles, pendingAssociated{
		name:         name,
		data:         append([]byte(nil), data...),
		mimeType:     mimeType,
		relationship: rel,
		description:  desc,
	})
}

// AttachAssociated attaches an associated file directly to this page's /AF array.
func (p *Page) AttachAssociated(name string, data []byte, mimeType string, rel AFRelationship, desc string) {
	if rel == "" {
		rel = AFUnspecified
	}
	p.associatedFiles = append(p.associatedFiles, pendingAssociated{
		name:         name,
		data:         append([]byte(nil), data...),
		mimeType:     mimeType,
		relationship: rel,
		description:  desc,
	})
}

func (d *Document) buildAFSpecs(list []pendingAssociated) []rawRef {
	if len(list) == 0 {
		return nil
	}
	refs := make([]rawRef, 0, len(list))
	for _, af := range list {
		stmDict := Dict{
			"Type":   Name("EmbeddedFile"),
			"Params": Dict{"Size": int64(len(af.data))},
		}
		if af.mimeType != "" {
			stmDict["Subtype"] = Name(af.mimeType)
		}
		stmRef := rawRef(len(d.raw))
		d.raw = append(d.raw, &rawStream{dict: stmDict, data: af.data})

		rel := af.relationship
		if rel == "" {
			rel = AFUnspecified
		}
		nameBytes := String(textStringBytes(af.name))
		spec := Dict{
			"Type":           Name("Filespec"),
			"F":              nameBytes,
			"UF":             nameBytes,
			"EF":             Dict{"F": stmRef, "UF": stmRef},
			"AFRelationship": Name(string(rel)),
		}
		if af.description != "" {
			spec["Desc"] = String(textStringBytes(af.description))
		}
		if af.encryptedPayload != nil {
			ep := Dict{
				"Type":    Name("EncryptedPayload"),
				"Subtype": Name(af.encryptedPayload.Subtype),
			}
			if af.encryptedPayload.Version != "" {
				ep["Version"] = String(textStringBytes(af.encryptedPayload.Version))
			}
			spec["EP"] = ep
		}
		specRef := rawRef(len(d.raw))
		d.raw = append(d.raw, spec)
		refs = append(refs, specRef)
	}
	return refs
}

// AssociatedFiles returns the associated files referenced by the catalog's /AF array.
func (r *Reader) AssociatedFiles() []AssociatedFile {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	return r.readAFArray(cat["AF"], -1)
}

// PageAssociatedFiles returns the associated files referenced by the given
// 0-based page's /AF array.
func (r *Reader) PageAssociatedFiles(page int) ([]AssociatedFile, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	return r.readAFArray(r.pages[page].dict["AF"], page), nil
}

func (r *Reader) readAFOne(v any, page int) (AssociatedFile, bool) {
	att, ok := r.attachment(v, page)
	if !ok {
		return AssociatedFile{}, false
	}
	rel := AFUnspecified
	if spec, ok := r.resolve(v).(Dict); ok {
		if n, ok := r.resolve(spec["AFRelationship"]).(Name); ok {
			rel = AFRelationship(n)
		}
	}
	return AssociatedFile{Attachment: att, Relationship: rel}, true
}

func (r *Reader) readAFArray(v any, page int) []AssociatedFile {
	switch resolved := r.resolve(v).(type) {
	case Array:
		var out []AssociatedFile
		for _, item := range resolved {
			if af, ok := r.readAFOne(item, page); ok {
				out = append(out, af)
			}
		}
		return out
	case Dict:
		if af, ok := r.readAFOne(v, page); ok {
			return []AssociatedFile{af}
		}
	}
	return nil
}

// --- Page-Level OutputIntents (ISO 32000-2 §14.11.5) ---

// OutputIntent describes a PDF /OutputIntent dictionary (catalog or page-level).
type OutputIntent struct {
	Subtype                   string // e.g. "GTS_PDFX", "GTS_PDFA1", "ISO_PDFE1"
	OutputConditionIdentifier string
	OutputCondition           string
	RegistryName              string
	Info                      string
	ICCProfile                []byte
	ICCComponents             int    // 1, 3, or 4 when ICCProfile is set
	SpectralData              []byte // optional PDF 2.0 /SpectralData CxF/X-4 XML stream
}

// SetOutputIntent attaches a PDF 2.0 page-level /OutputIntents entry to p.
func (p *Page) SetOutputIntent(oi OutputIntent) {
	p.outputIntents = append(p.outputIntents, oi)
}

// PageOutputIntents reads page-level /OutputIntents from the given 0-based page.
func (r *Reader) PageOutputIntents(page int) ([]OutputIntent, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	return r.readOutputIntents(r.pages[page].dict["OutputIntents"]), nil
}

func (r *Reader) readOutputIntents(v any) []OutputIntent {
	arr, ok := r.resolve(v).(Array)
	if !ok {
		return nil
	}
	var out []OutputIntent
	for _, item := range arr {
		d, ok := r.resolve(item).(Dict)
		if !ok {
			continue
		}
		var oi OutputIntent
		if s, ok := r.resolve(d["S"]).(Name); ok {
			oi.Subtype = string(s)
		}
		str := func(k Name) string {
			if s, ok := r.resolve(d[k]).(String); ok {
				return decodeTextString(s)
			}
			return ""
		}
		oi.OutputConditionIdentifier = str("OutputConditionIdentifier")
		oi.OutputCondition = str("OutputCondition")
		oi.RegistryName = str("RegistryName")
		oi.Info = str("Info")
		if stm, ok := r.resolve(d["DestOutputProfile"]).(*rawStream); ok {
			if raw, err := r.decodeStream(stm.dict, stm.data); err == nil {
				oi.ICCProfile = raw
			}
			oi.ICCComponents, _ = toInt(r.resolve(stm.dict["N"]))
		}
		if sd := r.resolve(d["SpectralData"]); sd != nil {
			switch st := sd.(type) {
			case *rawStream:
				oi.SpectralData, _ = r.decodeStream(st.dict, st.data)
			case Dict:
				if att, ok := r.attachment(d["SpectralData"], -1); ok {
					oi.SpectralData, _ = att.Data()
				}
			}
		}
		out = append(out, oi)
	}
	return out
}

func (d *Document) buildOutputIntentRefs(list []OutputIntent) []rawRef {
	if len(list) == 0 {
		return nil
	}
	refs := make([]rawRef, 0, len(list))
	for _, oi := range list {
		sub := oi.Subtype
		if sub == "" {
			sub = "GTS_PDFX"
		}
		od := Dict{
			"Type":                      Name("OutputIntent"),
			"S":                         Name(sub),
			"OutputConditionIdentifier": String(textStringBytes(oi.OutputConditionIdentifier)),
		}
		if oi.OutputCondition != "" {
			od["OutputCondition"] = String(textStringBytes(oi.OutputCondition))
		}
		if oi.RegistryName != "" {
			od["RegistryName"] = String(textStringBytes(oi.RegistryName))
		}
		if oi.Info != "" {
			od["Info"] = String(textStringBytes(oi.Info))
		}
		if len(oi.ICCProfile) > 0 {
			n := oi.ICCComponents
			if n != 1 && n != 3 && n != 4 {
				n = 3
			}
			iccRef := rawRef(len(d.raw))
			d.raw = append(d.raw, &rawStream{
				dict: Dict{"N": int64(n)},
				data: append([]byte(nil), oi.ICCProfile...),
			})
			od["DestOutputProfile"] = iccRef
		}
		if len(oi.SpectralData) > 0 {
			sdRef := rawRef(len(d.raw))
			d.raw = append(d.raw, &rawStream{
				dict: Dict{
					"Type":    Name("EmbeddedFile"),
					"Subtype": Name("application/cxf+xml"),
					"Params":  Dict{"Size": int64(len(oi.SpectralData))},
				},
				data: append([]byte(nil), oi.SpectralData...),
			})
			od["SpectralData"] = sdRef
		}
		ref := rawRef(len(d.raw))
		d.raw = append(d.raw, od)
		refs = append(refs, ref)
	}
	return refs
}

// --- Document Parts (/DPartRoot & /DPart, ISO 32000-2 §14.12) ---

// DPart represents one PDF 2.0 Document Part node grouping a range of pages
// with structured /DPM metadata.
type DPart struct {
	// StartPage and EndPage are 0-based inclusive page indices covered by this
	// leaf part (both -1 for non-leaf grouping nodes).
	StartPage int
	EndPage   int
	// Metadata holds key-value string entries stored under /DPM.
	Metadata map[string]string
	// Children holds nested sub-parts.
	Children []DPart
}

// SetDParts configures PDF 2.0 Document Parts (/DPartRoot in the catalog).
func (d *Document) SetDParts(parts []DPart) {
	d.dparts = append([]DPart(nil), parts...)
}

type dpartAlloc struct {
	rootNum      int
	topNodeNum   int
	nodeNums     []int
	leafPagePart map[int]int // pageIdx -> leaf DPart objNum
}

func (d *Document) allocDParts(alloc func() int) *dpartAlloc {
	if len(d.dparts) == 0 {
		return nil
	}
	da := &dpartAlloc{
		rootNum:      alloc(),
		topNodeNum:   alloc(),
		leafPagePart: make(map[int]int),
	}
	var countNodes func(list []DPart)
	countNodes = func(list []DPart) {
		for _, p := range list {
			num := alloc()
			da.nodeNums = append(da.nodeNums, num)
			if len(p.Children) == 0 && p.StartPage >= 0 && p.EndPage >= p.StartPage {
				for pg := p.StartPage; pg <= p.EndPage && pg < len(d.pages); pg++ {
					da.leafPagePart[pg] = num
				}
			}
			countNodes(p.Children)
		}
	}
	countNodes(d.dparts)
	return da
}

func (d *Document) writeDParts(ow *offsetWriter, ctx *writeCtx, da *dpartAlloc,
	pageNums []int, beginObj func(int), endObj func()) {
	if da == nil {
		return
	}
	litCtx := *ctx
	litCtx.refsAreLiteral = true

	// Build flat assignment matching allocDParts traversal order.
	idx := 0
	var collectNums func(list []DPart) []int
	type nodeRec struct {
		part      DPart
		num       int
		parentNum int
		childNums []int
	}
	var recs []nodeRec
	collectNums = func(list []DPart) []int {
		out := make([]int, len(list))
		for i, p := range list {
			myNum := da.nodeNums[idx]
			idx++
			out[i] = myNum
			recIdx := len(recs)
			recs = append(recs, nodeRec{part: p, num: myNum})
			ch := collectNums(p.Children)
			recs[recIdx].childNums = ch
		}
		return out
	}
	topKids := collectNums(d.dparts)
	// Fill parentNum for each record.
	parentOf := make(map[int]int)
	for _, k := range topKids {
		parentOf[k] = da.topNodeNum
	}
	for _, rec := range recs {
		for _, c := range rec.childNums {
			parentOf[c] = rec.num
		}
	}

	beginObj(da.rootNum)
	writeValue(ow, Dict{
		"Type":          Name("DPartRoot"),
		"DPartRootNode": Ref{Num: da.topNodeNum},
	}, &litCtx)
	ow.str("\n")
	endObj()

	beginObj(da.topNodeNum)
	topArr := make(Array, len(topKids))
	for i, k := range topKids {
		topArr[i] = Ref{Num: k}
	}
	writeValue(ow, Dict{
		"Type":   Name("DPart"),
		"DParts": topArr,
	}, &litCtx)
	ow.str("\n")
	endObj()

	for _, rec := range recs {
		beginObj(rec.num)
		nd := Dict{
			"Type":   Name("DPart"),
			"Parent": Ref{Num: parentOf[rec.num]},
		}
		if len(rec.childNums) > 0 {
			arr := make(Array, len(rec.childNums))
			for i, c := range rec.childNums {
				arr[i] = Ref{Num: c}
			}
			nd["DParts"] = arr
		} else if rec.part.StartPage >= 0 && rec.part.EndPage >= rec.part.StartPage &&
			rec.part.StartPage < len(pageNums) && rec.part.EndPage < len(pageNums) {
			nd["Start"] = Ref{Num: pageNums[rec.part.StartPage]}
			nd["End"] = Ref{Num: pageNums[rec.part.EndPage]}
		}
		if len(rec.part.Metadata) > 0 {
			dpm := Dict{}
			for k, v := range rec.part.Metadata {
				dpm[Name(k)] = String(textStringBytes(v))
			}
			nd["DPM"] = dpm
		}
		writeValue(ow, nd, &litCtx)
		ow.str("\n")
		endObj()
	}
}

// DParts reads the PDF 2.0 Document Parts tree from the catalog's /DPartRoot.
func (r *Reader) DParts() []DPart {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	root, ok := r.resolve(cat["DPartRoot"]).(Dict)
	if !ok {
		return nil
	}
	topNode, ok := r.resolve(root["DPartRootNode"]).(Dict)
	if !ok {
		return nil
	}
	const maxDPartNodes = 65536
	seen := make(map[int]bool)
	if topRef, ok := root["DPartRootNode"].(Ref); ok {
		seen[topRef.Num] = true
	}
	totalNodes := 0
	var readList func(v any, depth int) []DPart
	readList = func(v any, depth int) []DPart {
		if depth > 32 || totalNodes >= maxDPartNodes {
			return nil
		}
		if ref, ok := v.(Ref); ok {
			if seen[ref.Num] {
				return nil
			}
			seen[ref.Num] = true
		}
		arr, ok := r.resolve(v).(Array)
		if !ok {
			return nil
		}
		var out []DPart
		for _, item := range arr {
			if totalNodes >= maxDPartNodes {
				break
			}
			if ref, ok := item.(Ref); ok {
				if seen[ref.Num] {
					continue
				}
				seen[ref.Num] = true
			}
			d, ok := r.resolve(item).(Dict)
			if !ok {
				continue
			}
			totalNodes++
			dp := DPart{StartPage: -1, EndPage: -1}
			if sr, ok := d["Start"].(Ref); ok {
				dp.StartPage = r.pageIndexByObjNum(sr.Num)
			}
			if er, ok := d["End"].(Ref); ok {
				dp.EndPage = r.pageIndexByObjNum(er.Num)
			}
			if dpm, ok := r.resolve(d["DPM"]).(Dict); ok {
				dp.Metadata = make(map[string]string, len(dpm))
				for k, val := range dpm {
					if s, ok := r.resolve(val).(String); ok {
						dp.Metadata[string(k)] = decodeTextString(s)
					}
				}
			}
			dp.Children = readList(d["DParts"], depth+1)
			out = append(out, dp)
		}
		return out
	}
	return readList(topNode["DParts"], 0)
}
