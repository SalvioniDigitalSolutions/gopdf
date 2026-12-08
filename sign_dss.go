package gopdf

import (
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"time"
)

// Document Security Store (/DSS) for PAdES-LTV (ISO 32000-2 §12.8.4.3).
//
// All validation material (certificates, CRLs, OCSP responses) is stored and
// read purely locally as PDF stream objects inside the document's /DSS
// catalog dictionary; gopdf never fetches revocation data over a network.

// VRIEntry holds validation-related information associated with one specific
// signature inside /DSS /VRI, keyed by the uppercase SHA-1 hex digest of the
// signature's /Contents bytes.
type VRIEntry struct {
	Certs     [][]byte
	CRLs      [][]byte
	OCSPs     [][]byte
	Timestamp time.Time
}

// DSSData represents a document's /DSS (Document Security Store) dictionary.
type DSSData struct {
	Certs [][]byte
	CRLs  [][]byte
	OCSPs [][]byte
	VRI   map[string]VRIEntry
}

// VRIKey returns the uppercase 40-character SHA-1 hex key identifying this
// signature inside /DSS /VRI (ISO 32000-2 §12.8.4.3).
func (s Signature) VRIKey() string {
	if len(s.blob) == 0 {
		return ""
	}
	sum := sha1.Sum(s.blob)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// DSS reads the document's /DSS (Document Security Store) dictionary from the
// catalog, returning nil if absent.
func (r *Reader) DSS() *DSSData {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	d, ok := r.resolve(cat["DSS"]).(Dict)
	if !ok {
		return nil
	}
	readStreams := func(v any) [][]byte {
		arr, ok := r.resolve(v).(Array)
		if !ok {
			return nil
		}
		var out [][]byte
		for _, item := range arr {
			if stm, ok := r.resolve(item).(*rawStream); ok {
				if data, err := r.decodeStream(stm.dict, stm.data); err == nil {
					out = append(out, data)
				}
			}
		}
		return out
	}
	out := &DSSData{
		Certs: readStreams(d["Certs"]),
		CRLs:  readStreams(d["CRLs"]),
		OCSPs: readStreams(d["OCSPs"]),
	}
	if vriDict, ok := r.resolve(d["VRI"]).(Dict); ok {
		out.VRI = make(map[string]VRIEntry, len(vriDict))
		for k, val := range vriDict {
			vd, ok := r.resolve(val).(Dict)
			if !ok {
				continue
			}
			ent := VRIEntry{
				Certs: readStreams(vd["Cert"]),
				CRLs:  readStreams(vd["CRL"]),
				OCSPs: readStreams(vd["OCSP"]),
			}
			if tu, ok := r.resolve(vd["TU"]).(String); ok {
				ent.Timestamp = parsePDFDate(string(tu))
			}
			out.VRI[string(k)] = ent
		}
	}
	return out
}

// AddDSS writes or merges local validation data (certificates, CRLs, OCSP
// responses, and per-signature /VRI entries) into the catalog's /DSS
// dictionary as an incremental update, leaving existing signatures intact.
func (u *Updater) AddDSS(data DSSData) error {
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	var dss Dict
	if existing, ok := u.resolveForEdit(cat["DSS"]).(Dict); ok {
		dss = cloneDict(existing)
	} else {
		dss = Dict{"Type": Name("DSS")}
	}
	addStreamRefs := func(existing any, blobs [][]byte) Array {
		var refs Array
		if arr, ok := u.resolveForEdit(existing).(Array); ok {
			refs = append(refs, arr...)
		}
		for _, b := range blobs {
			if len(b) == 0 {
				continue
			}
			num := u.add(&rawStream{dict: Dict{}, data: append([]byte(nil), b...)})
			refs = append(refs, Ref{Num: num})
		}
		return refs
	}
	if len(data.Certs) > 0 {
		dss["Certs"] = addStreamRefs(dss["Certs"], data.Certs)
	}
	if len(data.CRLs) > 0 {
		dss["CRLs"] = addStreamRefs(dss["CRLs"], data.CRLs)
	}
	if len(data.OCSPs) > 0 {
		dss["OCSPs"] = addStreamRefs(dss["OCSPs"], data.OCSPs)
	}
	if len(data.VRI) > 0 {
		var vri Dict
		if existing, ok := u.resolveForEdit(dss["VRI"]).(Dict); ok {
			vri = cloneDict(existing)
		} else {
			vri = Dict{}
		}
		for key, ent := range data.VRI {
			normKey := Name(strings.ToUpper(key))
			var vd Dict
			if existingVD, ok := u.resolveForEdit(vri[normKey]).(Dict); ok {
				vd = cloneDict(existingVD)
			} else {
				vd = Dict{}
			}
			if len(ent.Certs) > 0 {
				vd["Cert"] = addStreamRefs(vd["Cert"], ent.Certs)
			}
			if len(ent.CRLs) > 0 {
				vd["CRL"] = addStreamRefs(vd["CRL"], ent.CRLs)
			}
			if len(ent.OCSPs) > 0 {
				vd["OCSP"] = addStreamRefs(vd["OCSP"], ent.OCSPs)
			}
			if !ent.Timestamp.IsZero() {
				vd["TU"] = String(strings.Trim(pdfDate(ent.Timestamp), "()"))
			}
			if existingRef, ok := vri[normKey].(Ref); ok {
				if _, pending := u.changed[existingRef.Num]; pending {
					u.set(existingRef.Num, vd)
					continue
				}
			}
			vri[normKey] = Ref{Num: u.add(vd)}
		}
		dss["VRI"] = vri
	}

	if existingRef, ok := cat["DSS"].(Ref); ok {
		if _, pending := u.changed[existingRef.Num]; pending {
			u.set(existingRef.Num, dss)
			u.set(catNum, cat)
			return nil
		}
	}
	dssNum := u.add(dss)
	cat["DSS"] = Ref{Num: dssNum}
	u.set(catNum, cat)
	return nil
}
