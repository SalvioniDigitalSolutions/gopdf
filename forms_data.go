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
	written := 0
	for _, f := range fields {
		if f.Type == FieldButton || f.Type == FieldSignature {
			continue
		}
		if written > 0 {
			buf.WriteByte(' ')
		}
		written++
		buf.WriteString("<< /T ")
		writePDFString(&buf, f.Name)
		buf.WriteString(" /V ")
		if f.Type == FieldCheckbox || f.Type == FieldRadio {
			if f.Value == "" {
				buf.WriteString("/Off")
			} else {
				writeName(&buf, Name(f.Value))
			}
		} else if f.Type == FieldChoice && f.MultiSelect && strings.Contains(f.Value, "\n") {
			buf.WriteByte('[')
			first := true
			for _, part := range strings.Split(f.Value, "\n") {
				if part == "" {
					continue
				}
				if !first {
					buf.WriteByte(' ')
				}
				writePDFString(&buf, part)
				first = false
			}
			buf.WriteByte(']')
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
		if err == io.EOF {
			break
		}
		if err != nil {
			if p.pos < len(data) {
				p.pos++
				continue
			}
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
							if dict, isDict := v.(Dict); isDict {
								p.skipWS()
								if bytes.HasPrefix(data[p.pos:], []byte("stream")) &&
									(p.pos+len("stream") >= len(data) ||
										data[p.pos+len("stream")] == '\r' ||
										data[p.pos+len("stream")] == '\n') {
									p.pos += len("stream")
									if p.pos < len(data) && data[p.pos] == '\r' {
										p.pos++
									}
									if p.pos < len(data) && data[p.pos] == '\n' {
										p.pos++
									}
									start := p.pos
									length, hasLen := toInt(dict["Length"])
									if !hasLen {
										if ref, isRef := dict["Length"].(Ref); isRef {
											length, hasLen = toInt(objs[ref.Num])
										}
									}
									end := start + length
									if !hasLen || length < 0 || end > len(data) || !followedByEndstream(data, end) {
										idx := bytes.Index(data[start:], []byte("endstream"))
										if idx < 0 {
											objs[int(num)] = &rawStream{dict: dict, data: data[start:]}
											p.pos = len(data)
											continue
										}
										end = start + idx
										streamEnd := end
										for streamEnd > start && (data[streamEnd-1] == '\n' || data[streamEnd-1] == '\r') {
											streamEnd--
										}
										objs[int(num)] = &rawStream{dict: dict, data: data[start:streamEnd]}
										p.pos = end + len("endstream")
										continue
									}
									objs[int(num)] = &rawStream{dict: dict, data: data[start:end]}
									pos := end
									for pos < len(data) && isWS(data[pos]) {
										pos++
									}
									if bytes.HasPrefix(data[pos:], []byte("endstream")) {
										pos += len("endstream")
									}
									p.pos = pos
									continue
								}
							}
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

	const maxFDFFieldNodes = 16384
	// Stream values are decoded against one budget for the whole file: a
	// single compressed stream referenced from many fields would otherwise
	// be inflated once per field.
	streamBudget := maxDecodedStream
	var walkErr error
	seenArr := make(map[int]bool)
	seenField := make(map[int]bool)
	visitedNodes := 0
	var walkFields func(v any, prefix string, depth int)
	walkFields = func(v any, prefix string, depth int) {
		if depth > 16 || visitedNodes >= maxFDFFieldNodes || walkErr != nil {
			return
		}
		if ref, isRef := v.(Ref); isRef {
			if seenArr[ref.Num] {
				return
			}
			seenArr[ref.Num] = true
		}
		arr, ok := resolve(v, 0).(Array)
		if !ok {
			return
		}
		for _, item := range arr {
			if visitedNodes >= maxFDFFieldNodes {
				return
			}
			visitedNodes++
			if ref, isRef := item.(Ref); isRef {
				if seenField[ref.Num] {
					continue
				}
				seenField[ref.Num] = true
			}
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
				case Array:
					var parts []string
					for _, elem := range vt {
						switch et := resolve(elem, 0).(type) {
						case String:
							parts = append(parts, decodeTextString(et))
						case Name:
							parts = append(parts, string(et))
						}
					}
					fd.Fields[name] = strings.Join(parts, "\n")
				case *rawStream:
					if raw, err := decodeFDFStream(vt, resolve); err == nil {
						if len(raw) > streamBudget {
							walkErr = errors.New("gopdf: FDF field value streams exceed the decoded size limit")
							return
						}
						streamBudget -= len(raw)
						fd.Fields[name] = decodeTextString(String(raw))
					}
				}
			}
			if kids, hasK := d["Kids"]; hasK {
				walkFields(kids, name, depth+1)
			}
		}
	}
	walkFields(fdf["Fields"], "", 0)
	if walkErr != nil {
		return nil, walkErr
	}
	return fd, nil
}

func decodeFDFStream(stm *rawStream, resolve func(any, int) any) ([]byte, error) {
	var filters []Name
	switch f := resolve(stm.dict["Filter"], 0).(type) {
	case nil:
		return stm.data, nil
	case Name:
		filters = []Name{f}
	case Array:
		for _, e := range f {
			if n, ok := resolve(e, 0).(Name); ok {
				filters = append(filters, n)
			}
		}
	default:
		return nil, errSyntax
	}
	data := stm.data
	var err error
	for _, f := range filters {
		switch f {
		case "FlateDecode", "Fl":
			data, err = flateDecode(data)
		case "ASCIIHexDecode", "AHx":
			data, err = asciiHexDecode(data)
		case "ASCII85Decode", "A85":
			data, err = ascii85Decode(data)
		case "RunLengthDecode", "RL":
			data, err = runLengthDecode(data)
		case "LZWDecode", "LZW":
			data, err = lzwDecode(data, 1)
		default:
			return nil, fmt.Errorf("gopdf: unsupported FDF stream filter /%s", f)
		}
		if err != nil {
			return nil, err
		}
	}
	return data, nil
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
		if f.Type == FieldChoice && f.MultiSelect && strings.Contains(f.Value, "\n") {
			var vals []string
			for _, part := range strings.Split(f.Value, "\n") {
				if part != "" {
					vals = append(vals, part)
				}
			}
			list = append(list, xfdfField{Name: f.Name, Values: vals})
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
	const (
		maxXFDFDepth    = 64
		maxXFDFFields   = 16384
		maxXMLElemDepth = 256
	)
	type xfdfFrame struct {
		name   string
		depth  int
		values []string
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	fd := &FormData{Fields: make(map[string]string)}

	seenRoot := false
	elemDepth := 0
	inFields := false
	inValue := false
	valueDepth := 0
	fieldCount := 0
	var valBuf strings.Builder
	var stack []xfdfFrame

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gopdf: invalid XFDF: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			elemDepth++
			if elemDepth > maxXMLElemDepth {
				return nil, errors.New("gopdf: XFDF nesting exceeds maximum depth")
			}
			if !seenRoot {
				if t.Name.Local != "xfdf" {
					return nil, fmt.Errorf("gopdf: invalid XFDF: expected <xfdf> root element, got <%s>", t.Name.Local)
				}
				seenRoot = true
				continue
			}
			if elemDepth == 2 {
				switch t.Name.Local {
				case "f":
					for _, a := range t.Attr {
						if a.Name.Local == "href" {
							fd.File = a.Value
						}
					}
				case "fields":
					inFields = true
				}
				continue
			}
			if !inFields {
				continue
			}
			switch t.Name.Local {
			case "field":
				if len(stack) >= maxXFDFDepth {
					return nil, errors.New("gopdf: XFDF field nesting exceeds maximum depth")
				}
				fieldCount++
				if fieldCount > maxXFDFFields {
					return nil, errors.New("gopdf: XFDF exceeds maximum field count")
				}
				part := ""
				for _, a := range t.Attr {
					if a.Name.Local == "name" {
						part = a.Value
						break
					}
				}
				qname := part
				if len(stack) > 0 {
					parent := stack[len(stack)-1].name
					if parent != "" && part != "" {
						qname = parent + "." + part
					} else if part == "" {
						qname = parent
					}
				}
				stack = append(stack, xfdfFrame{name: qname, depth: elemDepth})
			case "value":
				if len(stack) > 0 && !inValue {
					inValue = true
					valueDepth = elemDepth
					valBuf.Reset()
				}
			}
		case xml.CharData:
			if inValue {
				valBuf.Write(t)
			}
		case xml.EndElement:
			if inValue && elemDepth == valueDepth {
				stack[len(stack)-1].values = append(stack[len(stack)-1].values, valBuf.String())
				inValue = false
			} else if inFields && len(stack) > 0 && t.Name.Local == "field" && elemDepth == stack[len(stack)-1].depth {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if len(top.values) > 0 && top.name != "" {
					fd.Fields[top.name] = strings.Join(top.values, "\n")
				}
			} else if inFields && elemDepth == 2 && t.Name.Local == "fields" {
				inFields = false
			}
			elemDepth--
		}
	}
	if !seenRoot {
		return nil, errors.New("gopdf: invalid XFDF: missing <xfdf> root element")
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
