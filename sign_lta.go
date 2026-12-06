package gopdf

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
)

// PAdES-LTA Standalone Document Timestamps (/Type /DocTimeStamp, /SubFilter
// /ETSI.RFC3161; ISO 32000-2 §12.8.5), /FieldMDP field-locking transforms
// (ISO 32000-1 §12.8.2.4, Table 255), and Signature Field Seed Values (/SV;
// ISO 32000-1 §12.7.4.5, Table 234).
//
// Everything operates 100% locally offline — no network calls are ever made.

// FieldMDP describes a /FieldMDP field-locking transform on a signature
// (ISO 32000-1 §12.8.2.4, Table 255).
type FieldMDP struct {
	// Action is "All" (lock all fields), "Include" (lock only Fields), or
	// "Exclude" (lock all fields except Fields).
	Action string
	// Fields lists fully-qualified field names (required when Action is
	// "Include" or "Exclude"; ignored when Action is "All").
	Fields []string
}

func validateFieldMDP(m *FieldMDP) error {
	if m == nil {
		return nil
	}
	switch m.Action {
	case "All":
		return nil
	case "Include", "Exclude":
		if len(m.Fields) == 0 {
			return fmt.Errorf("gopdf: FieldMDP action %q requires at least one field name", m.Action)
		}
		return nil
	default:
		return fmt.Errorf("gopdf: invalid FieldMDP action %q (want All, Include, or Exclude)", m.Action)
	}
}

func (m *FieldMDP) toSigRefDict() Dict {
	tp := Dict{
		"Type":   Name("TransformParams"),
		"Action": Name(m.Action),
		"V":      Name("1.2"),
	}
	if m.Action != "All" && len(m.Fields) > 0 {
		arr := make(Array, len(m.Fields))
		for i, f := range m.Fields {
			arr[i] = String(textStringBytes(f))
		}
		tp["Fields"] = arr
	}
	return Dict{
		"Type":            Name("SigRef"),
		"TransformMethod": Name("FieldMDP"),
		"TransformParams": tp,
	}
}

func parseFieldMDP(r *Reader, ref Dict) *FieldMDP {
	params, ok := r.resolve(ref["TransformParams"]).(Dict)
	if !ok {
		return nil
	}
	act, ok := r.resolve(params["Action"]).(Name)
	if !ok || act == "" {
		return nil
	}
	out := &FieldMDP{Action: string(act)}
	if arr, ok := r.resolve(params["Fields"]).(Array); ok {
		for _, e := range arr {
			if s, ok := r.resolve(e).(String); ok {
				out.Fields = append(out.Fields, decodeTextString(s))
			}
		}
	}
	return out
}

func (m *FieldMDP) toSigFieldLockDict() Dict {
	d := Dict{
		"Type":   Name("SigFieldLock"),
		"Action": Name(m.Action),
	}
	if m.Action != "All" && len(m.Fields) > 0 {
		arr := make(Array, len(m.Fields))
		for i, f := range m.Fields {
			arr[i] = String(textStringBytes(f))
		}
		d["Fields"] = arr
	}
	return d
}

func parseSigFieldLock(r *Reader, v any) *FieldMDP {
	d, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	act, ok := r.resolve(d["Action"]).(Name)
	if !ok || act == "" {
		return nil
	}
	out := &FieldMDP{Action: string(act)}
	if arr, ok := r.resolve(d["Fields"]).(Array); ok {
		for _, e := range arr {
			if s, ok := r.resolve(e).(String); ok {
				out.Fields = append(out.Fields, decodeTextString(s))
			}
		}
	}
	return out
}

// SignatureAppearance configures a visible signature box rendered on a page
// when signing (ISO 32000-1 §12.7.4.5).
type SignatureAppearance struct {
	// Page is the 0-based page index where the signature box is drawn.
	Page int
	// Rect is [x, y, w, h] in top-left page points. When signing an existing
	// unsigned signature field with non-empty Rect and Rect is zero, the
	// existing field's rectangle is reused.
	Rect [4]float64
	// Lines overrides the default label lines ("Digitally signed by ...",
	// "Reason: ...", "Location: ...", "Date: ...").
	Lines []string
	// BorderColor sets the frame stroke colour (defaults to gray).
	BorderColor *Color
	// Background fills the signature box when non-nil.
	Background *Color
	// TextColor sets the text colour (defaults to Black).
	TextColor Color
	// FontSize sets the text size in points (0 auto-fits to the box height).
	FontSize float64
}

func (u *Updater) addSignatureAppearance(w, h float64, opts SignOptions) Ref {
	app := opts.Appearance
	lines := app.Lines
	if len(lines) == 0 {
		who := opts.Name
		if who == "" && opts.Certificate != nil {
			who = opts.Certificate.Subject.CommonName
		}
		if who == "" {
			who = "Signed"
		}
		lines = append(lines, "Digitally signed by "+who)
		if opts.Reason != "" {
			lines = append(lines, "Reason: "+opts.Reason)
		}
		if opts.Location != "" {
			lines = append(lines, "Location: "+opts.Location)
		}
		lines = append(lines, "Date: "+opts.signingTime().UTC().Format("2006-01-02 15:04:05 UTC"))
	}
	fontSize := app.FontSize
	if fontSize <= 0 {
		fontSize = (h - 8) / (float64(len(lines)) * 1.35)
		if fontSize > 11 {
			fontSize = 11
		}
		if fontSize < 5 {
			fontSize = 5
		}
	}
	var content strings.Builder
	content.WriteString("q\n")
	if app.Background != nil {
		fmt.Fprintf(&content, "%s rg 0 0 %s %s re f\n", app.Background.components(), fl(w), fl(h))
	}
	border := Gray(100)
	if app.BorderColor != nil {
		border = *app.BorderColor
	}
	fmt.Fprintf(&content, "%s RG 1 w 0.5 0.5 %s %s re S\n", border.components(), fl(w-1), fl(h-1))
	fmt.Fprintf(&content, "2 2 %s %s re W n\n", fl(maxF(1, w-4)), fl(maxF(1, h-4)))
	content.WriteString("BT\n")
	fmt.Fprintf(&content, "/F1 %s Tf\n%s rg\n", fl(fontSize), app.TextColor.components())
	leading := fontSize * 1.25
	y := h - 4 - fontSize
	for _, ln := range lines {
		fmt.Fprintf(&content, "1 0 0 1 5 %s Tm (%s) Tj\n", fl(y), escapeString(winAnsiEncode(ln)))
		y -= leading
	}
	content.WriteString("ET\nQ")

	fontRef := Ref{Num: u.add(Dict{
		"Type":     Name("Font"),
		"Subtype":  Name("Type1"),
		"BaseFont": Name("Helvetica"),
		"Encoding": Name("WinAnsiEncoding"),
	})}
	stm := &rawStream{
		dict: Dict{
			"Type":      Name("XObject"),
			"Subtype":   Name("Form"),
			"BBox":      Array{float64(0), float64(0), w, h},
			"Resources": Dict{"Font": Dict{"F1": fontRef}},
		},
		data: []byte(content.String()),
	}
	return Ref{Num: u.add(stm)}
}

// DocumentTimestampOptions configures Updater.AddDocumentTimestamp for a
// PAdES-LTA standalone document timestamp (ISO 32000-2 §12.8.5, /Type
// /DocTimeStamp, /SubFilter /ETSI.RFC3161).
type DocumentTimestampOptions struct {
	// FieldName is the signature field name; defaults to a unique "DocTimeStampN".
	FieldName string
	// ReservedBytes is the byte capacity reserved for the DER-encoded RFC 3161
	// TimeStampToken (defaults to 8192).
	ReservedBytes int
	// LocalTSA generates the RFC 3161 TimeStampToken completely locally using
	// BuildTimestampToken when TimestampFunc is nil.
	LocalTSA *LocalTimestampOptions
	// TimestampFunc, when non-nil, is called locally with the exact concatenated
	// ByteRange bytes of the PDF and returns a DER-encoded RFC 3161
	// TimeStampToken. No network I/O is ever performed by gopdf.
	TimestampFunc func(coveredBytes []byte) ([]byte, error)
}

// AddDocumentTimestamp appends a standalone RFC 3161 Document Timestamp
// (/Type /DocTimeStamp, /SubFilter /ETSI.RFC3161) as an incremental update
// (ISO 32000-2 §12.8.5, ETSI EN 319 142-1 PAdES-LTA).
//
// Typical PAdES-LTA sequence (100% offline):
//  1. Sign with SignOptions{PAdES: true, TimestampFunc: ...}
//  2. Embed validation material with Updater.AddDSS(...)
//  3. Seal the archive with Updater.AddDocumentTimestamp(...)
func (u *Updater) AddDocumentTimestamp(opts DocumentTimestampOptions) error {
	if u.signing != nil {
		return errors.New("gopdf: cannot combine Sign and AddDocumentTimestamp in the same incremental update")
	}
	if opts.TimestampFunc == nil && (opts.LocalTSA == nil || opts.LocalTSA.Certificate == nil || opts.LocalTSA.Key == nil) {
		return errors.New("gopdf: AddDocumentTimestamp requires TimestampFunc or LocalTSA with Certificate and Key")
	}
	if opts.FieldName == "" {
		existing := make(map[string]bool)
		for _, s := range u.r.Signatures() {
			existing[s.Field] = true
		}
		for i := 1; ; i++ {
			cand := fmt.Sprintf("DocTimeStamp%d", i)
			if !existing[cand] {
				opts.FieldName = cand
				break
			}
		}
	}
	if opts.ReservedBytes <= 0 {
		opts.ReservedBytes = defaultSigReserve
	}
	u.docTimestamp = &opts
	return nil
}

func (u *Updater) prepareDocumentTimestamp() error {
	opts := u.docTimestamp
	sig := Dict{
		"Type":      Name("DocTimeStamp"),
		"Filter":    Name("Adobe.PPKLite"),
		"SubFilter": Name("ETSI.RFC3161"),
	}
	u.sigValueNum = u.add(sig)
	u.sigFieldNum = u.add(Dict{
		"FT":      Name("Sig"),
		"T":       String(textStringBytes(opts.FieldName)),
		"V":       Ref{Num: u.sigValueNum},
		"Type":    Name("Annot"),
		"Subtype": Name("Widget"),
		"Rect":    Array{float64(0), float64(0), float64(0), float64(0)},
		"F":       int64(132),
	})

	rootRef, ok := u.r.trailer["Root"].(Ref)
	if !ok {
		return errors.New("gopdf: the catalog is not an indirect object")
	}
	root, ok := u.r.resolve(rootRef).(Dict)
	if !ok {
		return errors.New("gopdf: document has no catalog")
	}
	acro, _ := u.r.resolve(root["AcroForm"]).(Dict)
	newAcro := cloneDict(acro)
	fields, _ := u.r.resolve(newAcro["Fields"]).(Array)
	newAcro["Fields"] = append(append(Array{}, fields...), Ref{Num: u.sigFieldNum})
	newAcro["SigFlags"] = int64(3)

	newRoot := cloneDict(root)
	newRoot["AcroForm"] = newAcro
	u.set(rootRef.Num, newRoot)

	pageNum, ok := u.r.pageObjectNumber(0)
	if !ok {
		return errors.New("gopdf: the first page is not an indirect object")
	}
	pageDict := cloneDict(u.pageDict(pageNum, 0))
	annots, _ := u.r.resolve(pageDict["Annots"]).(Array)
	pageDict["Annots"] = append(append(Array{}, annots...), Ref{Num: u.sigFieldNum})
	u.set(pageNum, pageDict)
	return nil
}

// --- Signature Field Seed Values (/SV, ISO 32000-1 Table 234) ---

// SignatureSeedValue describes constraints stored in a signature field's /SV
// seed value dictionary (ISO 32000-1 §12.7.4.5, Table 234).
// All entries are passive metadata; gopdf never performs network fetches.
type SignatureSeedValue struct {
	Filter           string   // /Filter (e.g. "Adobe.PPKLite")
	SubFilters       []string // /SubFilter (e.g. "ETSI.CAdES.detached")
	DigestMethods    []string // /DigestMethod (e.g. "SHA256", "SHA384", "SHA512")
	Reasons          []string // /Reasons
	LegalAttestation []string // /LegalAttestation
	AddRevInfo       *bool    // /AddRevInfo
	MDP              int      // /MDP << /P n >> (1..3; 0 = omitted)
	TimeStampURL     string   // /TimeStamp << /URL ... >> (passive metadata only)
	TimeStampFlags   int      // /TimeStamp << /Ff ... >>
	CertKeyUsage     []string // /Cert << /KeyUsage [...] >> (Table 235)
	Flags            int      // /Ff required-constraint bitmask
}

func (sv *SignatureSeedValue) toDict() Dict {
	if sv == nil {
		return nil
	}
	d := Dict{"Type": Name("SV"), "V": 2.0}
	if sv.Filter != "" {
		d["Filter"] = Name(sv.Filter)
	}
	if len(sv.SubFilters) > 0 {
		arr := make(Array, len(sv.SubFilters))
		for i, s := range sv.SubFilters {
			arr[i] = Name(s)
		}
		d["SubFilter"] = arr
	}
	if len(sv.DigestMethods) > 0 {
		arr := make(Array, len(sv.DigestMethods))
		for i, s := range sv.DigestMethods {
			arr[i] = String(s)
		}
		d["DigestMethod"] = arr
	}
	if len(sv.Reasons) > 0 {
		arr := make(Array, len(sv.Reasons))
		for i, s := range sv.Reasons {
			arr[i] = String(textStringBytes(s))
		}
		d["Reasons"] = arr
	}
	if len(sv.LegalAttestation) > 0 {
		arr := make(Array, len(sv.LegalAttestation))
		for i, s := range sv.LegalAttestation {
			arr[i] = String(textStringBytes(s))
		}
		d["LegalAttestation"] = arr
	}
	if sv.AddRevInfo != nil {
		d["AddRevInfo"] = *sv.AddRevInfo
	}
	if sv.MDP >= 1 && sv.MDP <= 3 {
		d["MDP"] = Dict{"P": int64(sv.MDP)}
	}
	if sv.TimeStampURL != "" || sv.TimeStampFlags != 0 {
		ts := Dict{}
		if sv.TimeStampURL != "" {
			ts["URL"] = String(sv.TimeStampURL)
		}
		if sv.TimeStampFlags != 0 {
			ts["Ff"] = int64(sv.TimeStampFlags)
		}
		d["TimeStamp"] = ts
	}
	if len(sv.CertKeyUsage) > 0 {
		ku := make(Array, len(sv.CertKeyUsage))
		for i, s := range sv.CertKeyUsage {
			ku[i] = String(s)
		}
		d["Cert"] = Dict{
			"Type":     Name("SVCert"),
			"KeyUsage": ku,
		}
	}
	if sv.Flags != 0 {
		d["Ff"] = int64(sv.Flags)
	}
	return d
}

func parseSignatureSeedValue(r *Reader, v any) *SignatureSeedValue {
	d, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	sv := &SignatureSeedValue{}
	if f, ok := r.resolve(d["Filter"]).(Name); ok {
		sv.Filter = string(f)
	}
	if arr, ok := r.resolve(d["SubFilter"]).(Array); ok {
		for _, e := range arr {
			if n, ok := r.resolve(e).(Name); ok {
				sv.SubFilters = append(sv.SubFilters, string(n))
			}
		}
	}
	if arr, ok := r.resolve(d["DigestMethod"]).(Array); ok {
		for _, e := range arr {
			if s, ok := r.resolve(e).(String); ok {
				sv.DigestMethods = append(sv.DigestMethods, decodeTextString(s))
			}
		}
	}
	if arr, ok := r.resolve(d["Reasons"]).(Array); ok {
		for _, e := range arr {
			if s, ok := r.resolve(e).(String); ok {
				sv.Reasons = append(sv.Reasons, decodeTextString(s))
			}
		}
	}
	if arr, ok := r.resolve(d["LegalAttestation"]).(Array); ok {
		for _, e := range arr {
			if s, ok := r.resolve(e).(String); ok {
				sv.LegalAttestation = append(sv.LegalAttestation, decodeTextString(s))
			}
		}
	}
	if b, ok := r.resolve(d["AddRevInfo"]).(bool); ok {
		sv.AddRevInfo = &b
	}
	if mdp, ok := r.resolve(d["MDP"]).(Dict); ok {
		if p, ok := toInt(r.resolve(mdp["P"])); ok {
			sv.MDP = p
		}
	}
	if ts, ok := r.resolve(d["TimeStamp"]).(Dict); ok {
		if u, ok := r.resolve(ts["URL"]).(String); ok {
			sv.TimeStampURL = decodeTextString(u)
		}
		if f, ok := toInt(r.resolve(ts["Ff"])); ok {
			sv.TimeStampFlags = f
		}
	}
	if cert, ok := r.resolve(d["Cert"]).(Dict); ok {
		if ku, ok := r.resolve(cert["KeyUsage"]).(Array); ok {
			for _, e := range ku {
				if s, ok := r.resolve(e).(String); ok {
					sv.CertKeyUsage = append(sv.CertKeyUsage, string(s))
				}
			}
		}
	}
	if ff, ok := toInt(r.resolve(d["Ff"])); ok {
		sv.Flags = ff
	}
	return sv
}

// AddSignatureField adds an unsigned signature form field (/FT /Sig) to the
// page with an optional /SV seed value dictionary (ISO 32000-1 §12.7.4.5).
// w and h may be 0 for an invisible signature field.
func (p *Page) AddSignatureField(name string, x, y, w, h float64, opts FieldOptions, seed *SignatureSeedValue) error {
	if name == "" {
		return errors.New("gopdf: a signature field needs a name")
	}
	if w < 0 || h < 0 {
		return fmt.Errorf("gopdf: signature field %q has negative dimensions", name)
	}
	if err := validateFieldMDP(opts.SignatureLock); err != nil {
		return err
	}
	var ap []byte
	if w > 0 && h > 0 {
		var b strings.Builder
		b.WriteString("q\n")
		fieldFrame(&b, w, h, opts)
		b.WriteString("Q")
		ap = []byte(b.String())
	} else {
		ap = []byte("")
	}
	field := &acroField{
		name:      name,
		ftype:     "Sig",
		flags:     fieldFlags(opts),
		tooltip:   opts.Tooltip,
		aa:        opts.AdditionalActions,
		seedValue: seed,
		sigLock:   opts.SignatureLock,
	}
	field.widgets = []*acroWidget{{
		page:   p,
		rect:   p.pdfRect(x, y, w, h),
		states: map[string][]byte{"": ap},
		order:  []string{""},
		apNums: map[string]int{},
	}}
	return p.doc.addField(field)
}

// SignatureSeedValues returns the /SV seed value dictionaries for all
// signature fields in the document that declare one, keyed by fully-qualified
// field name.
func (r *Reader) SignatureSeedValues() map[string]SignatureSeedValue {
	out := make(map[string]SignatureSeedValue)
	for _, f := range r.FormFields() {
		if f.Type == FieldSignature && f.SeedValue != nil {
			out[f.Name] = *f.SeedValue
		}
	}
	return out
}

// buildDocTimestampBlob computes the RFC 3161 TimeStampToken covering the
// concatenated ByteRange segments of file.
func buildDocTimestampBlob(opts DocumentTimestampOptions, part1, part2 []byte) ([]byte, error) {
	var covered bytes.Buffer
	covered.Grow(len(part1) + len(part2))
	covered.Write(part1)
	covered.Write(part2)
	if opts.TimestampFunc != nil {
		return opts.TimestampFunc(covered.Bytes())
	}
	return BuildTimestampToken(*opts.LocalTSA, covered.Bytes())
}
