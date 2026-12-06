package gopdf

import (
	"errors"
	"sort"
)

// DeveloperExtension describes one entry in the document catalog's /Extensions
// dictionary (ISO 32000-1 §7.12, Tables 28 and 31).
type DeveloperExtension struct {
	// Prefix is the ISO-registered developer prefix (e.g. "ADBE", "ISO_").
	Prefix string
	// BaseVersion is the PDF version the extension is based on (e.g. "1.7", "2.0").
	BaseVersion string
	// ExtensionLevel is the integer extension level for this prefix.
	ExtensionLevel int
}

// Extensions returns the developer extensions declared in the document
// catalog's /Extensions dictionary, sorted by Prefix.
func (r *Reader) Extensions() []DeveloperExtension {
	extDict, ok := r.resolve(r.Catalog()["Extensions"]).(Dict)
	if !ok || len(extDict) == 0 {
		return nil
	}
	var out []DeveloperExtension
	for _, key := range sortedKeys(extDict) {
		entry, ok := r.resolve(extDict[key]).(Dict)
		if !ok {
			continue
		}
		ext := DeveloperExtension{Prefix: string(key)}
		if bv, ok := r.resolve(entry["BaseVersion"]).(Name); ok {
			ext.BaseVersion = string(bv)
		}
		if lvl, ok := toInt(r.resolve(entry["ExtensionLevel"])); ok {
			ext.ExtensionLevel = lvl
		}
		out = append(out, ext)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Prefix < out[j].Prefix })
	return out
}

func (e DeveloperExtension) toDict() Dict {
	bv := e.BaseVersion
	if bv == "" {
		bv = "1.7"
	}
	return Dict{
		"Type":           Name("DeveloperExtensions"),
		"BaseVersion":    Name(bv),
		"ExtensionLevel": int64(e.ExtensionLevel),
	}
}

// AddExtension records a developer extension dictionary in the document
// catalog's /Extensions entry (ISO 32000-1 §7.12).
func (d *Document) AddExtension(ext DeveloperExtension) error {
	if ext.Prefix == "" {
		return errors.New("gopdf: developer extension requires a non-empty Prefix")
	}
	for i := range d.extensions {
		if d.extensions[i].Prefix == ext.Prefix {
			d.extensions[i] = ext
			return nil
		}
	}
	d.extensions = append(d.extensions, ext)
	return nil
}

func (d *Document) buildExtensionsDict() Dict {
	if len(d.extensions) == 0 {
		return nil
	}
	out := make(Dict, len(d.extensions))
	for _, ext := range d.extensions {
		out[Name(ext.Prefix)] = ext.toDict()
	}
	return out
}

// AddExtension adds or updates a developer extension entry in the catalog's
// /Extensions dictionary incrementally.
func (u *Updater) AddExtension(ext DeveloperExtension) error {
	if ext.Prefix == "" {
		return errors.New("gopdf: developer extension requires a non-empty Prefix")
	}
	var extDict Dict
	if existing, ok := u.r.resolve(u.pendingValue(u.catalogEntry("Extensions"))).(Dict); ok {
		extDict = existing.Clone()
	} else {
		extDict = Dict{}
	}
	extDict[Name(ext.Prefix)] = ext.toDict()
	return u.SetCatalogEntry("Extensions", extDict)
}
