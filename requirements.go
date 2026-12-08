package gopdf

import "errors"

// Document Requirements (ISO 32000-1 §12.10, Tables 267–268).

// RequirementHandler describes a /RH requirement handler dictionary (Table 265 / ISO 32000-2 Table 276).
type RequirementHandler struct {
	// Type is the handler type name (/S), e.g. "JS" or "NoOp".
	Type string
	// DisplayName is an optional human-readable handler description (/DisplayName).
	DisplayName string
	// Script is the optional handler script (/Script) for JS handlers.
	Script string
}

// Requirement describes one entry in the document catalog's /Requirements
// array (ISO 32000-1 §12.10, Table 267).
type Requirement struct {
	// Type is the requirement type (/S), e.g. "EnableJavaScripts",
	// "OCInteract", "DigitalSignature", "RichMedia", "Video", "Audio", "3DMarkup".
	Type string
	// Version is the optional minimum viewer version string (/V).
	Version string
	// Handlers lists optional requirement handlers (/RH).
	Handlers []RequirementHandler
}

func (req Requirement) toDict() Dict {
	d := Dict{
		"Type": Name("Requirement"),
		"S":    Name(req.Type),
	}
	if req.Version != "" {
		d["V"] = String(textStringBytes(req.Version))
	}
	if len(req.Handlers) > 0 {
		arr := make(Array, 0, len(req.Handlers))
		for _, h := range req.Handlers {
			hd := Dict{"Type": Name("ReqHandler")}
			if h.Type != "" {
				hd["S"] = Name(h.Type)
			}
			if h.DisplayName != "" {
				hd["DisplayName"] = String(textStringBytes(h.DisplayName))
			}
			if h.Script != "" {
				hd["Script"] = String(textStringBytes(h.Script))
			}
			arr = append(arr, hd)
		}
		d["RH"] = arr
	}
	return d
}

// Requirements returns the document requirements listed in the catalog's
// /Requirements array (ISO 32000-1 §12.10).
func (r *Reader) Requirements() []Requirement {
	arr, ok := r.resolve(r.Catalog()["Requirements"]).(Array)
	if !ok || len(arr) == 0 {
		return nil
	}
	var out []Requirement
	for _, elem := range arr {
		d, ok := r.resolve(elem).(Dict)
		if !ok {
			continue
		}
		s, ok := r.resolve(d["S"]).(Name)
		if !ok {
			continue
		}
		req := Requirement{Type: string(s)}
		if v, ok := r.resolve(d["V"]).(String); ok {
			req.Version = decodeTextString(v)
		}
		if rh, ok := r.resolve(d["RH"]).(Array); ok {
			for _, hElem := range rh {
				hd, ok := r.resolve(hElem).(Dict)
				if !ok {
					continue
				}
				var h RequirementHandler
				if s, ok := r.resolve(hd["S"]).(Name); ok {
					h.Type = string(s)
				} else if t, ok := r.resolve(hd["T"]).(Name); ok {
					// Fallback for legacy non-conforming files that wrote /T.
					h.Type = string(t)
				}
				if dn, ok := r.resolve(hd["DisplayName"]).(String); ok {
					h.DisplayName = decodeTextString(dn)
				}
				switch sc := r.resolve(hd["Script"]).(type) {
				case String:
					h.Script = decodeTextString(sc)
				case *rawStream:
					if raw, err := r.decodeStream(sc.dict, sc.data); err == nil {
						h.Script = decodeTextString(raw)
					}
				}
				req.Handlers = append(req.Handlers, h)
			}
		}
		out = append(out, req)
	}
	return out
}

// AddRequirement appends a document requirement to the catalog's /Requirements
// array (ISO 32000-1 §12.10).
func (d *Document) AddRequirement(req Requirement) error {
	if req.Type == "" {
		return errors.New("gopdf: document requirement needs a non-empty Type")
	}
	d.requirements = append(d.requirements, req)
	return nil
}

func (d *Document) buildRequirementsArray() Array {
	if len(d.requirements) == 0 {
		return nil
	}
	arr := make(Array, len(d.requirements))
	for i, req := range d.requirements {
		arr[i] = req.toDict()
	}
	return arr
}

// AddRequirement appends a document requirement to the catalog's /Requirements
// array incrementally.
func (u *Updater) AddRequirement(req Requirement) error {
	if req.Type == "" {
		return errors.New("gopdf: document requirement needs a non-empty Type")
	}
	var arr Array
	if existing, ok := u.r.resolve(u.pendingValue(u.catalogEntry("Requirements"))).(Array); ok {
		arr = existing.Clone()
	}
	arr = append(arr, req.toDict())
	return u.SetCatalogEntry("Requirements", arr)
}
