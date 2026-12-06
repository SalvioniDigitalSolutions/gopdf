package gopdf

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Forms Data Format (FDF, ISO 32000-1 §12.7.7) and XML Forms Data Format
// (XFDF, ISO 19444) import/export — 100% local, zero network calls.

// FormData holds form field values parsed from an FDF or XFDF payload.
type FormData struct {
	// File is the referenced source PDF filename (/F in FDF, <f href> in XFDF).
	File string
	// Fields maps fully qualified dot-separated field names to values.
	Fields map[string]string
}

// ExportFDF writes the document's current interactive form field values in
// Forms Data Format (%FDF-1.2, ISO 32000-1 §12.7.7) to w.
func (r *Reader) ExportFDF(w io.Writer, sourceFile string) error {
	fields := r.FormFields()
	var buf bytes.Buffer
	buf.WriteString("%FDF-1.2\n%\xe2\xe3\xcf\xd3\n")
	buf.WriteString("1 0 obj\n<< /FDF <<")
	if sourceFile != "" {
		buf.WriteString(" /F ")
		writePDFString(&buf, sourceFile)
	}
	buf.WriteString(" /Fields [")
	for i, f := range fields {
		if f.Type == FieldButton || f.Type == FieldSignature {
			continue
		}
		if i > 0 {
			buf.WriteByte(' ')
		}
		buf.WriteString("<< /T ")
		writePDFString(&buf, f.Name)
		buf.WriteString(" /V ")
		if f.Type == FieldCheckbox || f.Type == FieldRadio {
			if f.Value == "" {
				buf.WriteString("/Off")
			} else {
				writeName(&buf, Name(f.Value))
			}
		} else {
			writePDFString(&buf, f.Value)
		}
		buf.WriteString(" >>")
	}
	buf.WriteString("] >> >>\nendobj\n")
	buf.WriteString("trailer\n<< /Root 1 0 R >>\n%%EOF\n")
	_, err := w.Write(buf.Bytes())
	return err
}

func writePDFString(w *bytes.Buffer, s string) {
	b := textStringBytes(s)
	w.WriteByte('(')
	for _, c := range b {
		switch c {
		case '\\', '(', ')':
			w.WriteByte('\\')
			w.WriteByte(c)
		case '\r':
			w.WriteString(`\r`)
		case '\n':
			w.WriteString(`\n`)
		default:
			w.WriteByte(c)
		}
	}
	w.WriteByte(')')
}

// ParseFDF parses a Forms Data Format (%FDF-1.x, ISO 32000-1 §12.7.7) byte
// slice and returns its source file reference and field values.
func ParseFDF(data []byte) (*FormData, error) {
	if !bytes.Contains(data[:min(len(data), 1024)], []byte("%FDF-")) {
		return nil, errors.New("gopdf: not an FDF file (missing %FDF- header)")
	}
	// Parse indirect objects directly using our parser so FDF files without
	// cross-reference tables (allowed by §12.7.7.2) parse cleanly.
	objs := make(map[int]any)
	var trailer Dict
	p := &parser{data: data}
	for {
		tok, err := p.next()
		if err != nil {
			break
		}
		if kw, ok := tok.(opKeyword); ok && kw == "trailer" {
			if v, err := p.next(); err == nil {
				if d, ok := v.(Dict); ok {
					trailer = d
				}
			}
			continue
		}
		if num, ok := tok.(int64); ok {
			save := p.pos
			gen, err1 := p.next()
			kw, err2 := p.next()
			if err1 == nil && err2 == nil {
				if _, isInt := gen.(int64); isInt {
					if op, isKw := kw.(opKeyword); isKw && op == "obj" {
						if v, err := p.next(); err == nil {
							objs[int(num)] = v
						}
						continue
					}
				}
			}
			p.pos = save
		}
	}
	var resolve func(v any, depth int) any
	resolve = func(v any, depth int) any {
		if depth > 16 {
			return v
		}
		if ref, ok := v.(Ref); ok {
			return resolve(objs[ref.Num], depth+1)
		}
		return v
	}

	var catalog Dict
	if trailer != nil {
		catalog, _ = resolve(trailer["Root"], 0).(Dict)
	}
	if catalog == nil {
		for _, v := range objs {
			if d, ok := v.(Dict); ok {
				if _, hasFDF := d["FDF"]; hasFDF {
					catalog = d
					break
				}
			}
		}
	}
	if catalog == nil {
		return nil, errors.New("gopdf: FDF file has no /FDF dictionary")
	}
	fdf, ok := resolve(catalog["FDF"], 0).(Dict)
	if !ok {
		return nil, errors.New("gopdf: FDF /FDF entry is not a dictionary")
	}
	fd := &FormData{Fields: make(map[string]string)}
	switch fv := resolve(fdf["F"], 0).(type) {
	case String:
		fd.File = decodeTextString(fv)
	case Dict:
		if uf, ok := resolve(fv["UF"], 0).(String); ok {
			fd.File = decodeTextString(uf)
		} else if fs, ok := resolve(fv["F"], 0).(String); ok {
			fd.File = decodeTextString(fs)
		}
	}

	var walkFields func(v any, prefix string, depth int)
	walkFields = func(v any, prefix string, depth int) {
		if depth > 16 {
			return
		}
		arr, ok := resolve(v, 0).(Array)
		if !ok {
			return
		}
		for _, item := range arr {
			d, ok := resolve(item, 0).(Dict)
			if !ok {
				continue
			}
			name := prefix
			if t, ok := resolve(d["T"], 0).(String); ok {
				part := decodeTextString(t)
				if name == "" {
					name = part
				} else {
					name += "." + part
				}
			}
			if val, hasV := d["V"]; hasV && name != "" {
				switch vt := resolve(val, 0).(type) {
				case String:
					fd.Fields[name] = decodeTextString(vt)
				case Name:
					if vt == "Off" {
						fd.Fields[name] = ""
					} else {
						fd.Fields[name] = string(vt)
					}
				}
			}
			if kids, hasK := d["Kids"]; hasK {
				walkFields(kids, name, depth+1)
			}
		}
	}
	walkFields(fdf["Fields"], "", 0)
	return fd, nil
}

// ImportFDF parses an FDF payload and applies its field values incrementally
// to the document.
func (u *Updater) ImportFDF(data []byte) error {
	fd, err := ParseFDF(data)
	if err != nil {
		return err
	}
	if len(fd.Fields) == 0 {
		return nil
	}
	return u.SetFormValues(fd.Fields)
}

// --- XFDF (ISO 19444) ---

type xfdfDoc struct {
	XMLName xml.Name    `xml:"http://ns.adobe.com/xfdf/ xfdf"`
	Space   string      `xml:"xml:space,attr,omitempty"`
	File    *xfdfFile   `xml:"f,omitempty"`
	Fields  *xfdfFields `xml:"fields,omitempty"`
}

type xfdfFile struct {
	Href string `xml:"href,attr"`
}

type xfdfFields struct {
	Field []xfdfField `xml:"field"`
}

type xfdfField struct {
	Name   string      `xml:"name,attr"`
	Values []string    `xml:"value"`
	Fields []xfdfField `xml:"field"`
}

// ExportXFDF writes the document's current interactive form field values in
// XML Forms Data Format (XFDF, ISO 19444) to w.
func (r *Reader) ExportXFDF(w io.Writer, sourceFile string) error {
	fields := r.FormFields()
	doc := xfdfDoc{Space: "preserve"}
	if sourceFile != "" {
		doc.File = &xfdfFile{Href: sourceFile}
	}
	var list []xfdfField
	for _, f := range fields {
		if f.Type == FieldButton || f.Type == FieldSignature {
			continue
		}
		val := f.Value
		if (f.Type == FieldCheckbox || f.Type == FieldRadio) && val == "" {
			val = "Off"
		}
		list = append(list, xfdfField{Name: f.Name, Values: []string{val}})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	if len(list) > 0 {
		doc.Fields = &xfdfFields{Field: list}
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

// ParseXFDF parses an XML Forms Data Format (XFDF) document and returns its
// source file reference and field values (joining nested <field> elements
// with ".").
func ParseXFDF(data []byte) (*FormData, error) {
	var parsed struct {
		XMLName xml.Name    `xml:"xfdf"`
		File    *xfdfFile   `xml:"f"`
		Fields  *xfdfFields `xml:"fields"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("gopdf: invalid XFDF: %w", err)
	}
	fd := &FormData{Fields: make(map[string]string)}
	if parsed.File != nil {
		fd.File = parsed.File.Href
	}
	var walk func(list []xfdfField, prefix string)
	walk = func(list []xfdfField, prefix string) {
		for _, f := range list {
			name := f.Name
			if prefix != "" && name != "" {
				name = prefix + "." + name
			} else if name == "" {
				name = prefix
			}
			if len(f.Values) > 0 && name != "" {
				v := strings.Join(f.Values, "\n")
				if v == "Off" {
					v = ""
				}
				fd.Fields[name] = v
			}
			if len(f.Fields) > 0 {
				walk(f.Fields, name)
			}
		}
	}
	if parsed.Fields != nil {
		walk(parsed.Fields.Field, "")
	}
	return fd, nil
}

// ImportXFDF parses an XFDF payload and applies its field values incrementally
// to the document.
func (u *Updater) ImportXFDF(data []byte) error {
	fd, err := ParseXFDF(data)
	if err != nil {
		return err
	}
	if len(fd.Fields) == 0 {
		return nil
	}
	return u.SetFormValues(fd.Fields)
}
