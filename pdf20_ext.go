package gopdf

import (
	"bytes"
	"crypto"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// PDF 2.0 (ISO 32000-2) Unencrypted Wrapper Documents (§7.6.7) and Spectrally
// Defined Colours / CxF/X-4 (§8.6.6.5, §14.11.5, ISO 17972-4).

// --- Unencrypted Wrapper Documents (ISO 32000-2 §7.6.7) ---

// EncryptedPayloadInfo describes the encrypted payload embedded inside an
// ISO 32000-2 §7.6.7 unencrypted wrapper PDF document.
type EncryptedPayloadInfo struct {
	// FileName is the embedded payload file name (e.g. "protected.pdf").
	FileName string
	// Subtype is the cryptographic filter / handler name (/EP /Subtype).
	Subtype string
	// Version is the optional handler version string (/EP /Version).
	Version string
	// Description is an optional human-readable note (/Desc).
	Description string
	// Data holds the raw encrypted payload bytes.
	Data []byte
}

// SetEncryptedPayloadWrapper configures this document as an ISO 32000-2 §7.6.7
// unencrypted wrapper carrying payload as an embedded file with
// /AFRelationship /EncryptedPayload, /EP dictionary, and hidden collection
// view (/Collection << /View /H /D <FileName> >>).
func (d *Document) SetEncryptedPayloadWrapper(payload EncryptedPayloadInfo) error {
	if payload.FileName == "" {
		return errors.New("gopdf: encrypted payload requires a non-empty FileName")
	}
	if payload.Subtype == "" {
		return errors.New("gopdf: encrypted payload requires a non-empty Subtype")
	}
	if len(payload.Data) == 0 {
		return errors.New("gopdf: encrypted payload requires non-empty Data")
	}
	d.SetPDF20()
	d.SetCollection(Collection{
		View:       "H",
		InitialDoc: payload.FileName,
	})
	ep := EncryptedPayloadInfo{
		FileName:    payload.FileName,
		Subtype:     payload.Subtype,
		Version:     payload.Version,
		Description: payload.Description,
		Data:        append([]byte(nil), payload.Data...),
	}
	entry := pendingAssociated{
		name:             ep.FileName,
		data:             ep.Data,
		mimeType:         "application/pdf",
		relationship:     AFEncryptedPayload,
		description:      ep.Description,
		encryptedPayload: &ep,
	}
	replaced := false
	for i := range d.associatedFiles {
		if d.associatedFiles[i].encryptedPayload != nil {
			d.associatedFiles[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		d.associatedFiles = append(d.associatedFiles, entry)
	}
	return nil
}

// NewEncryptedWrapper builds a one-page PDF 2.0 unencrypted wrapper document
// displaying coverText to readers that lack the custom cryptographic handler,
// while carrying payload per ISO 32000-2 §7.6.7.
func NewEncryptedWrapper(coverText string, payload EncryptedPayloadInfo) (*Document, error) {
	doc := New()
	p := doc.AddPage()
	if coverText != "" {
		p.SetFont(Helvetica, 12)
		p.TextWrapped(72, 72, p.Width()-144, 18, coverText)
	}
	if err := doc.SetEncryptedPayloadWrapper(payload); err != nil {
		return nil, err
	}
	return doc, nil
}

// EncryptedPayload inspects the document for an ISO 32000-2 §7.6.7 unencrypted
// wrapper payload (/AFRelationship /EncryptedPayload and /EP dictionary),
// returning (nil, nil) if the document is not an unencrypted wrapper.
func (r *Reader) EncryptedPayload() (*EncryptedPayloadInfo, error) {
	cat := r.Catalog()
	if cat == nil {
		return nil, nil
	}
	trySpec := func(v any) (*EncryptedPayloadInfo, error) {
		spec, ok := r.resolve(v).(Dict)
		if !ok {
			return nil, nil
		}
		rel, _ := r.resolve(spec["AFRelationship"]).(Name)
		epDict, hasEP := r.resolve(spec["EP"]).(Dict)
		if rel != Name(AFEncryptedPayload) && !hasEP {
			return nil, nil
		}
		att, ok := r.attachment(v, -1)
		if !ok {
			return nil, errors.New("gopdf: encrypted payload file specification has no embedded stream")
		}
		data, err := att.Data()
		if err != nil {
			return nil, err
		}
		info := &EncryptedPayloadInfo{
			FileName:    att.Name,
			Description: att.Description,
			Data:        data,
		}
		if hasEP {
			if sub, ok := r.resolve(epDict["Subtype"]).(Name); ok {
				info.Subtype = string(sub)
			}
			if ver, ok := r.resolve(epDict["Version"]).(String); ok {
				info.Version = decodeTextString(ver)
			}
		}
		return info, nil
	}
	for _, elem := range arrayOf(r, cat["AF"]) {
		info, err := trySpec(elem)
		if info != nil || err != nil {
			return info, err
		}
	}
	if names, ok := r.resolve(cat["Names"]).(Dict); ok {
		for _, e := range r.nameTree(names["EmbeddedFiles"], 0) {
			info, err := trySpec(e.value)
			if info != nil || err != nil {
				return info, err
			}
		}
	}
	return nil, nil
}

// OpenEncryptedPayload extracts the embedded PDF payload from an ISO 32000-2
// §7.6.7 unencrypted wrapper document and opens it with password.
func (r *Reader) OpenEncryptedPayload(password string) (*Reader, error) {
	ep, err := r.EncryptedPayload()
	if err != nil {
		return nil, err
	}
	if ep == nil {
		return nil, errors.New("gopdf: document is not an unencrypted wrapper with an encrypted payload")
	}
	return NewReaderPassword(ep.Data, password)
}

// OpenEncryptedPayloadPublicKey extracts the embedded PDF payload from an
// ISO 32000-2 §7.6.7 unencrypted wrapper document and opens it using public-key
// credentials.
func (r *Reader) OpenEncryptedPayloadPublicKey(cert *x509.Certificate, key crypto.Decrypter) (*Reader, error) {
	ep, err := r.EncryptedPayload()
	if err != nil {
		return nil, err
	}
	if ep == nil {
		return nil, errors.New("gopdf: document is not an unencrypted wrapper with an encrypted payload")
	}
	return NewReaderPublicKey(ep.Data, cert, key)
}

// --- Spectrally Defined Colours — CxF/X-4 (ISO 32000-2 §8.6.6.5, §14.11.5) ---

// SpectralColor represents one spot colour's spectral reflectance curve from a
// CxF/X-4 (ISO 17972-4) XML colour specification.
type SpectralColor struct {
	// Name is the colorant name (e.g. "PANTONE 185 C").
	Name string
	// StartWavelength is the starting wavelength in nm (typically 380 or 400).
	StartWavelength int
	// StepWavelength is the spacing between adjacent samples in nm (default 10).
	StepWavelength int
	// Reflectance holds spectral reflectance factors in [0, 1].
	Reflectance []float64
}

type cxfDoc struct {
	XMLName   xml.Name     `xml:"http://colorexchangeformat.com/CxF3-core CxF"`
	Resources cxfResources `xml:"Resources"`
}

type cxfResources struct {
	ObjectCollection cxfObjectCollection `xml:"ObjectCollection"`
}

type cxfObjectCollection struct {
	Objects []cxfObject `xml:"Object"`
}

type cxfObject struct {
	ObjectType  string         `xml:"ObjectType,attr,omitempty"`
	Name        string         `xml:"Name,attr"`
	Id          string         `xml:"Id,attr,omitempty"`
	ColorValues cxfColorValues `xml:"ColorValues"`
}

type cxfColorValues struct {
	Spectra []cxfReflectanceSpectrum `xml:"ReflectanceSpectrum"`
}

type cxfReflectanceSpectrum struct {
	StartWL int    `xml:"StartWL,attr,omitempty"`
	StepWL  int    `xml:"StepWL,attr,omitempty"`
	Values  string `xml:",chardata"`
}

// BuildCxF serializes one or more spectral colours into a CxF/X-4 (ISO 17972-4)
// XML document suitable for embedding in a PDF 2.0 OutputIntent's /SpectralData
// stream or /AF associated file.
func BuildCxF(colors []SpectralColor) ([]byte, error) {
	if len(colors) == 0 {
		return nil, errors.New("gopdf: CxF requires at least one SpectralColor")
	}
	objs := make([]cxfObject, 0, len(colors))
	for i, sc := range colors {
		if sc.Name == "" {
			return nil, errors.New("gopdf: SpectralColor requires a non-empty Name")
		}
		if len(sc.Reflectance) == 0 {
			return nil, fmt.Errorf("gopdf: SpectralColor %q has no reflectance samples", sc.Name)
		}
		startWL := sc.StartWavelength
		if startWL <= 0 {
			startWL = 380
		}
		stepWL := sc.StepWavelength
		if stepWL <= 0 {
			stepWL = 10
		}
		parts := make([]string, len(sc.Reflectance))
		for j, v := range sc.Reflectance {
			parts[j] = strconv.FormatFloat(v, 'f', 4, 64)
		}
		objs = append(objs, cxfObject{
			ObjectType: "Target",
			Name:       sc.Name,
			Id:         fmt.Sprintf("C%d", i+1),
			ColorValues: cxfColorValues{
				Spectra: []cxfReflectanceSpectrum{{
					StartWL: startWL,
					StepWL:  stepWL,
					Values:  strings.Join(parts, " "),
				}},
			},
		})
	}
	doc := cxfDoc{
		Resources: cxfResources{
			ObjectCollection: cxfObjectCollection{Objects: objs},
		},
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// ParseCxF parses a CxF3 / CxF/X-4 XML document and returns all spectrally
// defined colorants it contains.
func ParseCxF(data []byte) ([]SpectralColor, error) {
	var parsed struct {
		XMLName   xml.Name `xml:"CxF"`
		Resources struct {
			ObjectCollection struct {
				Objects []cxfObject `xml:"Object"`
			} `xml:"ObjectCollection"`
		} `xml:"Resources"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("gopdf: invalid CxF XML: %w", err)
	}
	var out []SpectralColor
	for _, obj := range parsed.Resources.ObjectCollection.Objects {
		for _, sp := range obj.ColorValues.Spectra {
			fields := strings.Fields(sp.Values)
			if len(fields) == 0 {
				continue
			}
			vals := make([]float64, 0, len(fields))
			for _, f := range fields {
				v, err := strconv.ParseFloat(f, 64)
				if err != nil {
					return nil, fmt.Errorf("gopdf: invalid CxF reflectance sample %q: %w", f, err)
				}
				vals = append(vals, v)
			}
			startWL := sp.StartWL
			if startWL <= 0 {
				startWL = 380
			}
			stepWL := sp.StepWL
			if stepWL <= 0 {
				stepWL = 10
			}
			out = append(out, SpectralColor{
				Name:            obj.Name,
				StartWavelength: startWL,
				StepWavelength:  stepWL,
				Reflectance:     vals,
			})
		}
	}
	return out, nil
}

// CIE 1931 2-degree standard observer colour matching functions multiplied by
// CIE D65 illuminant, 380..730 nm in 10 nm steps (36 entries), normalized so
// that a uniform 1.0 reflectance yields D65 white (X=0.95047, Y=1.0, Z=1.08883).
var cieD65Observer380to730 = [36][3]float64{
	{0.0001, 0.0000, 0.0003}, // 380
	{0.0002, 0.0000, 0.0011}, // 390
	{0.0011, 0.0000, 0.0053}, // 400
	{0.0038, 0.0001, 0.0181}, // 410
	{0.0119, 0.0004, 0.0571}, // 420
	{0.0232, 0.0009, 0.1135}, // 430
	{0.0345, 0.0023, 0.1731}, // 440
	{0.0372, 0.0042, 0.1959}, // 450
	{0.0324, 0.0067, 0.1859}, // 460
	{0.0212, 0.0099, 0.1400}, // 470
	{0.0104, 0.0151, 0.0884}, // 480
	{0.0033, 0.0213, 0.0477}, // 490
	{0.0005, 0.0334, 0.0281}, // 500
	{0.0009, 0.0513, 0.0161}, // 510
	{0.0063, 0.0704, 0.0078}, // 520
	{0.0168, 0.0878, 0.0043}, // 530
	{0.0286, 0.0942, 0.0020}, // 540
	{0.0427, 0.0979, 0.0009}, // 550
	{0.0562, 0.0942, 0.0004}, // 560
	{0.0694, 0.0867, 0.0002}, // 570
	{0.0830, 0.0789, 0.0001}, // 580
	{0.0861, 0.0635, 0.0001}, // 590
	{0.0904, 0.0537, 0.0001}, // 600
	{0.0850, 0.0426, 0.0000}, // 610
	{0.0709, 0.0316, 0.0000}, // 620
	{0.0506, 0.0209, 0.0000}, // 630
	{0.0354, 0.0138, 0.0000}, // 640
	{0.0215, 0.0081, 0.0000}, // 650
	{0.0125, 0.0046, 0.0000}, // 660
	{0.0068, 0.0025, 0.0000}, // 670
	{0.0035, 0.0013, 0.0000}, // 680
	{0.0015, 0.0005, 0.0000}, // 690
	{0.0008, 0.0003, 0.0000}, // 700
	{0.0004, 0.0001, 0.0000}, // 710
	{0.0002, 0.0001, 0.0000}, // 720
	{0.0001, 0.0000, 0.0000}, // 730
}

// ToSRGB converts the spectral reflectance curve to an approximate sRGB Color
// under CIE D65 illumination using the CIE 1931 2-degree standard observer.
func (s SpectralColor) ToSRGB() Color {
	if len(s.Reflectance) == 0 {
		return Black
	}
	startWL := s.StartWavelength
	if startWL <= 0 {
		startWL = 380
	}
	stepWL := s.StepWavelength
	if stepWL <= 0 {
		stepWL = 10
	}
	sampleAt := func(wl int) float64 {
		pos := float64(wl-startWL) / float64(stepWL)
		if math.IsNaN(pos) || math.IsInf(pos, 0) || pos <= 0 {
			return clamp01(s.Reflectance[0])
		}
		last := len(s.Reflectance) - 1
		if pos >= float64(last) {
			return clamp01(s.Reflectance[last])
		}
		i := int(pos)
		if i < 0 {
			return clamp01(s.Reflectance[0])
		}
		if i >= last {
			return clamp01(s.Reflectance[last])
		}
		t := pos - float64(i)
		return clamp01(s.Reflectance[i]*(1-t) + s.Reflectance[i+1]*t)
	}
	var X, Y, Z, sumY float64
	for i, cmf := range cieD65Observer380to730 {
		r := sampleAt(380 + i*10)
		X += r * cmf[0]
		Y += r * cmf[1]
		Z += r * cmf[2]
		sumY += cmf[1]
	}
	if sumY > 0 {
		X /= sumY
		Y /= sumY
		Z /= sumY
	}
	// XYZ (D65) -> linear sRGB (IEC 61966-2-1).
	rl := 3.2404542*X - 1.5371385*Y - 0.4985314*Z
	gl := -0.9692660*X + 1.8760108*Y + 0.0415560*Z
	bl := 0.0556434*X - 0.2040259*Y + 1.0572252*Z
	enc := func(c float64) uint8 {
		c = clamp01(c)
		if c <= 0.0031308 {
			c = 12.92 * c
		} else {
			c = 1.055*math.Pow(c, 1.0/2.4) - 0.055
		}
		return uint8(clamp01(c)*255 + 0.5)
	}
	return Color{R: enc(rl), G: enc(gl), B: enc(bl)}
}

// AddOutputIntent adds a catalog-level /OutputIntents entry (supporting PDF 2.0
// /SpectralData CxF/X-4 streams as well as ICC output profiles).
func (d *Document) AddOutputIntent(oi OutputIntent) {
	d.outputIntents = append(d.outputIntents, oi)
}

// OutputIntents reads the catalog-level /OutputIntents array.
func (r *Reader) OutputIntents() []OutputIntent {
	if cat := r.Catalog(); cat != nil {
		return r.readOutputIntents(cat["OutputIntents"])
	}
	return nil
}

// SpectralColors extracts and parses all CxF/X-4 spectrally defined colours
// attached to catalog or page OutputIntents (/SpectralData) or Associated
// Files (/AF with MIME type application/cxf+xml).
func (r *Reader) SpectralColors() ([]SpectralColor, error) {
	var all []SpectralColor
	parseBuf := func(raw []byte) error {
		if len(raw) == 0 {
			return nil
		}
		cols, err := ParseCxF(raw)
		if err != nil {
			return err
		}
		all = append(all, cols...)
		return nil
	}
	for _, oi := range r.OutputIntents() {
		if err := parseBuf(oi.SpectralData); err != nil {
			return nil, err
		}
	}
	for i := 0; i < r.NumPages(); i++ {
		ois, _ := r.PageOutputIntents(i)
		for _, oi := range ois {
			if err := parseBuf(oi.SpectralData); err != nil {
				return nil, err
			}
		}
	}
	for _, af := range r.AssociatedFiles() {
		if strings.EqualFold(af.MIMEType, "application/cxf+xml") {
			raw, err := af.Data()
			if err != nil {
				return nil, err
			}
			if err := parseBuf(raw); err != nil {
				return nil, err
			}
		}
	}
	return all, nil
}

// --- Extended PDF 2.0 Associated Files (/AF on StructElems, XObjects, Annotations, Marked Content; ISO 32000-2 §14.13) ---

// AssociatedFileSpec describes a file to associate with a PDF 2.0 structure
// element, XObject, annotation, or marked-content sequence.
type AssociatedFileSpec struct {
	Name         string
	Data         []byte
	MIMEType     string
	Relationship AFRelationship
	Description  string
}

type mcAFProp struct {
	resName string
	spec    pendingAssociated
}

func (s AssociatedFileSpec) toPending() pendingAssociated {
	rel := s.Relationship
	if rel == "" {
		rel = AFUnspecified
	}
	return pendingAssociated{
		name:         s.Name,
		data:         append([]byte(nil), s.Data...),
		mimeType:     s.MIMEType,
		relationship: rel,
		description:  s.Description,
	}
}

// BeginAssociatedFile starts a PDF 2.0 marked-content sequence associated with
// spec (/AF /AF<n> BDC ... EMC, ISO 32000-2 §14.13.5). Call EndAssociatedFile
// to close it.
func (p *Page) BeginAssociatedFile(spec AssociatedFileSpec) {
	p.mcAFDepth++
	resName := p.resName("AF", len(p.mcAFProps)+1)
	p.mcAFProps = append(p.mcAFProps, mcAFProp{
		resName: resName,
		spec:    spec.toPending(),
	})
	p.op("/AF /%s BDC", resName)
}

// EndAssociatedFile closes the innermost BeginAssociatedFile marked-content sequence.
func (p *Page) EndAssociatedFile() {
	if p.mcAFDepth <= 0 {
		return
	}
	p.mcAFDepth--
	p.op("EMC")
}

func (d *Document) buildStructAFSpecs() {
	if d.structRoot == nil {
		return
	}
	var walk func(n *StructTag)
	walk = func(n *StructTag) {
		if len(n.opts.AssociatedFiles) > 0 {
			pend := make([]pendingAssociated, len(n.opts.AssociatedFiles))
			for i, s := range n.opts.AssociatedFiles {
				pend[i] = s.toPending()
			}
			n.afRefs = d.buildAFSpecs(pend)
		}
		for _, ch := range n.children {
			walk(ch)
		}
	}
	walk(d.structRoot)
}

func (d *Document) buildMarkedContentAFProps(props []mcAFProp) []rawRef {
	if len(props) == 0 {
		return nil
	}
	out := make([]rawRef, 0, len(props))
	for _, mp := range props {
		specRefs := d.buildAFSpecs([]pendingAssociated{mp.spec})
		if len(specRefs) == 0 {
			continue
		}
		propObj := Dict{"AF": Array{specRefs[0]}}
		rr := rawRef(len(d.raw))
		d.raw = append(d.raw, propObj)
		out = append(out, rr)
	}
	return out
}

// MarkedContentAssociatedFiles returns all PDF 2.0 /AF associated files
// referenced by marked-content property lists in page's /Resources /Properties
// (accepting both direct /Type /Filespec or /EF-bearing property dicts per
// ISO 32000-2 §14.13.5 and << /AF [...] >> property dicts or Filespec arrays).
func (r *Reader) MarkedContentAssociatedFiles(page int) ([]AssociatedFile, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	res, _ := r.resolve(r.InheritedPageValue(page, "Resources")).(Dict)
	props, _ := r.resolve(res["Properties"]).(Dict)
	if props == nil {
		return nil, nil
	}
	var out []AssociatedFile
	for _, k := range sortedKeys(props) {
		raw := props[k]
		switch pv := r.resolve(raw).(type) {
		case Dict:
			if pv["AF"] != nil {
				out = append(out, r.readAFArray(pv["AF"], page)...)
			} else if r.resolve(pv["Type"]) == Name("Filespec") || pv["EF"] != nil {
				if af, ok := r.readAFOne(raw, page); ok {
					out = append(out, af)
				}
			}
		case Array:
			out = append(out, r.readAFArray(raw, page)...)
		}
	}
	return out, nil
}

// XObjectAssociatedFiles returns all PDF 2.0 /AF associated files attached to
// the named Image or Form XObject on page.
func (r *Reader) XObjectAssociatedFiles(page int, xobjName string) ([]AssociatedFile, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	res, _ := r.resolve(r.InheritedPageValue(page, "Resources")).(Dict)
	xos, _ := r.resolve(res["XObject"]).(Dict)
	if xos == nil {
		return nil, nil
	}
	stm, ok := r.resolve(xos[Name(strings.TrimPrefix(xobjName, "/"))]).(*rawStream)
	if !ok {
		return nil, fmt.Errorf("gopdf: XObject %q not found on page %d", xobjName, page)
	}
	return r.readAFArray(stm.dict["AF"], page), nil
}

func (u *Updater) addAFSpecObject(spec AssociatedFileSpec) Ref {
	p := spec.toPending()
	stmDict := Dict{
		"Type":   Name("EmbeddedFile"),
		"Params": Dict{"Size": int64(len(p.data))},
	}
	if p.mimeType != "" {
		stmDict["Subtype"] = Name(p.mimeType)
	}
	stmNum := u.add(&rawStream{dict: stmDict, data: p.data})
	fsDict := Dict{
		"Type":           Name("Filespec"),
		"F":              String(textStringBytes(p.name)),
		"UF":             String(textStringBytes(p.name)),
		"EF":             Dict{"F": Ref{Num: stmNum}, "UF": Ref{Num: stmNum}},
		"AFRelationship": Name(string(p.relationship)),
	}
	if p.description != "" {
		fsDict["Desc"] = String(textStringBytes(p.description))
	}
	return Ref{Num: u.add(fsDict)}
}

func (u *Updater) appendAFEntry(d Dict, fsRef Ref) {
	var af Array
	if oldAF := d["AF"]; oldAF != nil {
		switch ov := u.resolveForEdit(oldAF).(type) {
		case Array:
			af = append(af, ov...)
		case Dict:
			af = append(af, oldAF)
		}
	}
	af = append(af, fsRef)
	d["AF"] = af
}

// AttachXObjectAssociatedFile attaches a PDF 2.0 /AF associated file to an
// existing Image or Form XObject stream on page via incremental update.
func (u *Updater) AttachXObjectAssociatedFile(page int, xobjName string, spec AssociatedFileSpec) error {
	if page < 0 || page >= len(u.r.pages) {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	var resVal any
	if pageNum, ok := u.r.pageObjectNumber(page); ok {
		if pd := u.pageDict(pageNum, page); pd != nil && pd["Resources"] != nil {
			resVal = pd["Resources"]
		}
	}
	if resVal == nil {
		resVal = u.r.InheritedPageValue(page, "Resources")
	}
	res, _ := u.resolveForEdit(resVal).(Dict)
	xos, _ := u.resolveForEdit(res["XObject"]).(Dict)
	key := Name(strings.TrimPrefix(xobjName, "/"))
	ref, ok := xos[key].(Ref)
	if !ok {
		return fmt.Errorf("gopdf: XObject %q is not an indirect stream on page %d", xobjName, page)
	}
	stm, ok := u.resolveForEdit(ref).(*rawStream)
	if !ok {
		return fmt.Errorf("gopdf: XObject %q is not a stream", xobjName)
	}
	fsRef := u.addAFSpecObject(spec)
	nd := cloneDict(stm.dict)
	u.appendAFEntry(nd, fsRef)
	if existing, ok := u.changed[ref.Num].(*rawStream); ok {
		existing.dict = nd
		if adopted := u.adoptedByNum[ref.Num]; adopted != nil && adopted != existing {
			adopted.dict = nd
		}
	} else if adopted := u.adoptedByNum[ref.Num]; adopted != nil {
		adopted.dict = nd
		u.set(ref.Num, adopted)
	} else {
		u.set(ref.Num, &rawStream{dict: nd, data: stm.data})
	}
	return nil
}

// AttachAnnotationAssociatedFile attaches a PDF 2.0 /AF associated file to the
// annotIndex-th annotation on page via incremental update.
func (u *Updater) AttachAnnotationAssociatedFile(page, annotIndex int, spec AssociatedFileSpec) error {
	if page < 0 || page >= len(u.r.pages) {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	pageNum, hasPageNum := u.r.pageObjectNumber(page)
	var pd Dict
	if hasPageNum {
		pd = u.pageDict(pageNum, page)
	} else {
		pd = u.r.pages[page].dict
	}
	annots, ok := u.resolveForEdit(pd["Annots"]).(Array)
	if !ok || annotIndex < 0 || annotIndex >= len(annots) {
		return fmt.Errorf("gopdf: annotation index %d out of range on page %d", annotIndex, page)
	}
	if ref, ok := annots[annotIndex].(Ref); ok {
		ad, ok := u.resolveForEdit(ref).(Dict)
		if !ok {
			return fmt.Errorf("gopdf: annotation %d is not a dictionary", annotIndex)
		}
		fsRef := u.addAFSpecObject(spec)
		nd := cloneDict(ad)
		u.appendAFEntry(nd, fsRef)
		u.set(ref.Num, nd)
		return nil
	}
	ad, ok := annots[annotIndex].(Dict)
	if !ok {
		return fmt.Errorf("gopdf: annotation %d is not a dictionary", annotIndex)
	}
	if !hasPageNum {
		return fmt.Errorf("gopdf: page %d is not an indirect object", page)
	}
	fsRef := u.addAFSpecObject(spec)
	nd := cloneDict(ad)
	u.appendAFEntry(nd, fsRef)
	newAnnots := append(Array(nil), annots...)
	newAnnots[annotIndex] = nd
	return u.SetPageEntry(page, "Annots", newAnnots)
}
