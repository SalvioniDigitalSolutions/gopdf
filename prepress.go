package gopdf

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Document interchange & prepress dictionaries:
//   - Page-piece dictionaries (/PieceInfo, ISO 32000-1 §14.5)
//   - Web Capture metadata (/SpiderInfo, §14.10 — passive local metadata only)
//   - Printer's marks (AnnotPrinterMark, §14.11.3)
//   - Separation dictionaries (/SeparationInfo, §14.11.4)
//   - Trapping (/Trapped, AnnotTrapNet, §14.11.6)
//   - Open Prepress Interface (/OPI 1.3 & 2.0, §14.11.7)

// --- 14.5 Page-Piece Dictionaries (/PieceInfo) ---

// PieceData holds one application's private data dictionary inside a
// /PieceInfo dictionary (ISO 32000-1 §14.5, Table 353).
type PieceData struct {
	LastModified time.Time
	Private      Dict
}

func (pd PieceData) toDict() Dict {
	t := pd.LastModified
	if t.IsZero() {
		t = time.Now().UTC()
	}
	d := Dict{
		"LastModified": String(t.UTC().Format("D:20060102150405+00'00'")),
	}
	if pd.Private != nil {
		d["Private"] = pd.Private.Clone()
	}
	return d
}

func parsePieceInfoDict(r *Reader, v any) map[string]PieceData {
	d, ok := r.resolve(v).(Dict)
	if !ok || len(d) == 0 {
		return nil
	}
	out := make(map[string]PieceData, len(d))
	for _, k := range sortedKeys(d) {
		entry, ok := r.resolve(d[k]).(Dict)
		if !ok {
			continue
		}
		var pd PieceData
		if lm, ok := r.resolve(entry["LastModified"]).(String); ok {
			pd.LastModified = parsePDFDate(string(lm))
		}
		if priv, ok := r.resolve(entry["Private"]).(Dict); ok {
			pd.Private = priv.Clone()
		}
		out[string(k)] = pd
	}
	return out
}

// PieceInfo returns the document catalog's /PieceInfo application data
// dictionary (ISO 32000-1 §14.5).
func (r *Reader) PieceInfo() map[string]PieceData {
	return parsePieceInfoDict(r, r.Catalog()["PieceInfo"])
}

// PagePieceInfo returns the /PieceInfo application data dictionary on the
// 0-based page (ISO 32000-1 §14.5).
func (r *Reader) PagePieceInfo(page int) (map[string]PieceData, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	return parsePieceInfoDict(r, r.pages[page].dict["PieceInfo"]), nil
}

// SetPieceInfo stores application-private data under appName in the document
// catalog's /PieceInfo dictionary (ISO 32000-1 §14.5).
func (d *Document) SetPieceInfo(appName string, data PieceData) error {
	if appName == "" {
		return errors.New("gopdf: PieceInfo requires a non-empty application name")
	}
	if d.pieceInfo == nil {
		d.pieceInfo = make(map[string]PieceData)
	}
	d.pieceInfo[appName] = data
	return nil
}

// SetPieceInfo stores application-private data under appName in the page's
// /PieceInfo dictionary (ISO 32000-1 §14.5).
func (p *Page) SetPieceInfo(appName string, data PieceData) error {
	if appName == "" {
		return errors.New("gopdf: PieceInfo requires a non-empty application name")
	}
	if p.pieceInfo == nil {
		p.pieceInfo = make(map[string]PieceData)
	}
	p.pieceInfo[appName] = data
	return nil
}

func buildPieceInfoDict(m map[string]PieceData) Dict {
	if len(m) == 0 {
		return nil
	}
	out := make(Dict, len(m))
	for _, k := range sortedStringKeys(m) {
		out[Name(k)] = m[k].toDict()
	}
	return out
}

// SetPieceInfo sets or updates an entry in the catalog's /PieceInfo
// dictionary incrementally.
func (u *Updater) SetPieceInfo(appName string, data PieceData) error {
	if appName == "" {
		return errors.New("gopdf: PieceInfo requires a non-empty application name")
	}
	var pi Dict
	if existing, ok := u.r.resolve(u.pendingValue(u.catalogEntry("PieceInfo"))).(Dict); ok {
		pi = existing.Clone()
	} else {
		pi = Dict{}
	}
	pi[Name(appName)] = data.toDict()
	return u.SetCatalogEntry("PieceInfo", pi)
}

// SetPagePieceInfo sets or updates an entry in a 0-based page's /PieceInfo
// dictionary incrementally.
func (u *Updater) SetPagePieceInfo(page int, appName string, data PieceData) error {
	if page < 0 || page >= len(u.r.pages) {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	if appName == "" {
		return errors.New("gopdf: PieceInfo requires a non-empty application name")
	}
	num, ok := u.r.pageObjectNumber(page)
	if !ok {
		return fmt.Errorf("gopdf: page %d has no indirect object number", page)
	}
	pDict := u.r.pages[page].dict.Clone()
	if existing, ok := u.changed[num].(Dict); ok {
		pDict = existing.Clone()
	}
	var pi Dict
	if existing, ok := u.r.resolve(pDict["PieceInfo"]).(Dict); ok {
		pi = existing.Clone()
	} else {
		pi = Dict{}
	}
	pi[Name(appName)] = data.toDict()
	pDict["PieceInfo"] = pi
	u.set(num, pDict)
	return nil
}

// --- 14.10 Web Capture (/SpiderInfo — passive local metadata only) ---

// WebCaptureContentSet describes one Web Capture content set (/SPS or /SIS,
// ISO 32000-1 §14.10.4).
type WebCaptureContentSet struct {
	// Subtype is "SPS" (page set, default) or "SIS" (image set).
	Subtype      string
	ID           string
	Title        string
	ContentType  string // /CT (e.g. "text/html")
	CreationTime time.Time
	URLs         []string
}

// WebCaptureInfo describes the document catalog's /SpiderInfo dictionary
// (ISO 32000-1 §14.10.2, Table 355). Strictly passive metadata: gopdf never
// performs network fetches.
type WebCaptureInfo struct {
	Version     float64 // /V (default 1.0)
	ContentSets []WebCaptureContentSet
}

// SetWebCapture sets the catalog's /SpiderInfo Web Capture metadata
// dictionary (ISO 32000-1 §14.10).
func (d *Document) SetWebCapture(wc WebCaptureInfo) {
	d.webCapture = &wc
}

func (d *Document) buildWebCapture() any {
	if d.webCapture == nil {
		return nil
	}
	v := d.webCapture.Version
	if v == 0 {
		v = 1.0
	}
	var cArr Array
	for _, cs := range d.webCapture.ContentSets {
		sub := cs.Subtype
		if sub == "" {
			sub = "SPS"
		}
		cd := Dict{
			"Type": Name("SpiderContentSet"),
			"S":    Name(sub),
		}
		if cs.ID != "" {
			cd["ID"] = String(cs.ID)
		}
		if cs.Title != "" {
			cd["T"] = String(textStringBytes(cs.Title))
		}
		if cs.ContentType != "" {
			cd["CT"] = String(cs.ContentType)
		}
		if !cs.CreationTime.IsZero() {
			cd["TS"] = String(cs.CreationTime.UTC().Format("D:20060102150405+00'00'"))
		}
		if len(cs.URLs) > 0 {
			uArr := make(Array, len(cs.URLs))
			for i, u := range cs.URLs {
				uArr[i] = String(u)
			}
			cd["O"] = uArr
		}
		ref := rawRef(len(d.raw))
		d.raw = append(d.raw, cd)
		cArr = append(cArr, ref)
	}
	info := Dict{"V": v}
	if len(cArr) > 0 {
		info["C"] = cArr
	}
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, info)
	return ref
}

// WebCapture reads the catalog's /SpiderInfo dictionary (ISO 32000-1 §14.10),
// or returns nil if absent.
func (r *Reader) WebCapture() *WebCaptureInfo {
	d, ok := r.resolve(r.Catalog()["SpiderInfo"]).(Dict)
	if !ok {
		return nil
	}
	wc := &WebCaptureInfo{}
	wc.Version, _ = toFloat(r.resolve(d["V"]))
	for _, elem := range arrayOf(r, d["C"]) {
		cd, ok := r.resolve(elem).(Dict)
		if !ok {
			continue
		}
		var cs WebCaptureContentSet
		if s, ok := r.resolve(cd["S"]).(Name); ok {
			cs.Subtype = string(s)
		}
		if id, ok := r.resolve(cd["ID"]).(String); ok {
			cs.ID = string(id)
		}
		if t, ok := r.resolve(cd["T"]).(String); ok {
			cs.Title = decodeTextString(t)
		}
		if ct, ok := r.resolve(cd["CT"]).(String); ok {
			cs.ContentType = decodeTextString(ct)
		}
		if ts, ok := r.resolve(cd["TS"]).(String); ok {
			cs.CreationTime = parsePDFDate(string(ts))
		}
		for _, ue := range arrayOf(r, cd["O"]) {
			if s, ok := r.resolve(ue).(String); ok {
				cs.URLs = append(cs.URLs, string(s))
			}
		}
		wc.ContentSets = append(wc.ContentSets, cs)
	}
	return wc
}

// --- 14.11.3 Printer's Marks ---

// PrinterMarkOptions configures a PrinterMark annotation (§12.5.6.20, §14.11.3).
type PrinterMarkOptions struct {
	// MarkName is /MN (e.g. "ColorBar", "RegistrationTarget", "CutMarks").
	MarkName string
	// Draw optionally draws the printer's mark appearance stream in a local
	// top-left coordinate box of size (w, h).
	Draw func(*Page)
}

// PrinterMark describes a PrinterMark annotation read from a page.
type PrinterMark struct {
	Page     int
	Rect     [4]float64
	MarkName string
}

// AddPrinterMark adds a PrinterMark annotation (ISO 32000-1 §12.5.6.20, §14.11.3)
// with an optional appearance stream.
func (p *Page) AddPrinterMark(x, y, w, h float64, opts PrinterMarkOptions) {
	rect := p.pdfRect(x, y, w, h)
	d := Dict{
		"Type":    Name("Annot"),
		"Subtype": Name(AnnotPrinterMark),
		"Rect":    Array{rect[0], rect[1], rect[2], rect[3]},
		"F":       int64(68), // Print (4) + ReadOnly (64)
	}
	if opts.MarkName != "" {
		d["MN"] = Name(opts.MarkName)
	}
	var ap []byte
	if opts.Draw != nil {
		sub := &Page{doc: p.doc, w: w, h: h, state: newGstate()}
		opts.Draw(sub)
		ap = append([]byte(nil), sub.buf.Bytes()...)
	}
	p.annots = append(p.annots, &pendingAnnot{
		dict: d,
		ap:   ap,
		bbox: [4]float64{0, 0, w, h},
	})
}

// PagePrinterMarks lists all PrinterMark annotations on the 0-based page.
func (r *Reader) PagePrinterMarks(page int) ([]PrinterMark, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	arr, _ := r.resolve(r.pages[page].dict["Annots"]).(Array)
	var out []PrinterMark
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok || r.resolve(d["Subtype"]) != Name("PrinterMark") {
			continue
		}
		pm := PrinterMark{
			Page: page,
			Rect: topLeftRect(r, rectOf(r, d["Rect"]), page),
		}
		if mn, ok := r.resolve(d["MN"]).(Name); ok {
			pm.MarkName = string(mn)
		}
		out = append(out, pm)
	}
	return out, nil
}

// --- 14.11.4 Separation Dictionaries (/SeparationInfo) ---

// SeparationInfo describes a page's /SeparationInfo prepress dictionary
// (ISO 32000-1 §14.11.4, Table 364).
type SeparationInfo struct {
	// Pages holds 0-based page indices belonging to this separation set.
	Pages []int
	// DeviceColorant names the colorant represented by this page (e.g. "Cyan", "PANTONE 185 C").
	DeviceColorant string
	// ColorSpace optionally names the colour space (e.g. "DeviceCMYK").
	ColorSpace string
}

// SetSeparationInfo sets the page's /SeparationInfo dictionary (§14.11.4).
func (p *Page) SetSeparationInfo(info SeparationInfo) {
	p.separationInfo = &info
}

// PageSeparationInfo returns the /SeparationInfo dictionary on the 0-based
// page, or nil if absent.
func (r *Reader) PageSeparationInfo(page int) (*SeparationInfo, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	d, ok := r.resolve(r.pages[page].dict["SeparationInfo"]).(Dict)
	if !ok {
		return nil, nil
	}
	si := &SeparationInfo{}
	switch dc := r.resolve(d["DeviceColorant"]).(type) {
	case Name:
		si.DeviceColorant = string(dc)
	case String:
		si.DeviceColorant = decodeTextString(dc)
	}
	if cs, ok := r.resolve(d["ColorSpace"]).(Name); ok {
		si.ColorSpace = string(cs)
	}
	pageByObj := make(map[int]int, len(r.pages))
	for i := range r.pages {
		if num, ok := r.pageObjectNumber(i); ok {
			pageByObj[num] = i
		}
	}
	for _, pe := range arrayOf(r, d["Pages"]) {
		if ref, ok := pe.(Ref); ok {
			if idx, ok := pageByObj[ref.Num]; ok {
				si.Pages = append(si.Pages, idx)
			}
		}
	}
	return si, nil
}

// --- 14.11.6 Trap Network Annotations (AnnotTrapNet) ---

// TrapNetwork describes a TrapNet annotation (ISO 32000-1 §12.5.6.21, §14.11.6,
// Table 366).
type TrapNetwork struct {
	Page         int
	LastModified time.Time
	AnnotStates  []string // /AnnotStates names (e.g. "On", "Off")
	FontFauxing  []string // /FontFauxing names
	Draw         func(*Page)
}

// AddTrapNetwork adds a TrapNet annotation covering the page (ISO 32000-1 §14.11.6).
func (p *Page) AddTrapNetwork(tn TrapNetwork) {
	t := tn.LastModified
	if t.IsZero() {
		t = time.Now().UTC()
	}
	d := Dict{
		"Type":         Name("Annot"),
		"Subtype":      Name(AnnotTrapNet),
		"Rect":         Array{0.0, 0.0, p.w, p.h},
		"F":            int64(68), // Print + ReadOnly
		"LastModified": String(t.UTC().Format("D:20060102150405+00'00'")),
	}
	if len(tn.AnnotStates) > 0 {
		arr := make(Array, len(tn.AnnotStates))
		for i, s := range tn.AnnotStates {
			arr[i] = Name(s)
		}
		d["AnnotStates"] = arr
	}
	if len(tn.FontFauxing) > 0 {
		arr := make(Array, len(tn.FontFauxing))
		for i, s := range tn.FontFauxing {
			arr[i] = Name(s)
		}
		d["FontFauxing"] = arr
	}
	var ap []byte
	if tn.Draw != nil {
		sub := &Page{doc: p.doc, w: p.w, h: p.h, state: newGstate()}
		tn.Draw(sub)
		ap = append([]byte(nil), sub.buf.Bytes()...)
	}
	p.annots = append(p.annots, &pendingAnnot{
		dict: d,
		ap:   ap,
		bbox: [4]float64{0, 0, p.w, p.h},
	})
}

// PageTrapNetworks returns all TrapNet annotations on the 0-based page.
func (r *Reader) PageTrapNetworks(page int) ([]TrapNetwork, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	arr, _ := r.resolve(r.pages[page].dict["Annots"]).(Array)
	var out []TrapNetwork
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok || r.resolve(d["Subtype"]) != Name("TrapNet") {
			continue
		}
		tn := TrapNetwork{Page: page}
		if lm, ok := r.resolve(d["LastModified"]).(String); ok {
			tn.LastModified = parsePDFDate(string(lm))
		}
		for _, e := range arrayOf(r, d["AnnotStates"]) {
			if n, ok := r.resolve(e).(Name); ok {
				tn.AnnotStates = append(tn.AnnotStates, string(n))
			}
		}
		for _, e := range arrayOf(r, d["FontFauxing"]) {
			if n, ok := r.resolve(e).(Name); ok {
				tn.FontFauxing = append(tn.FontFauxing, string(n))
			}
		}
		out = append(out, tn)
	}
	return out, nil
}

// --- 14.11.7 Open Prepress Interface (/OPI 1.3 & 2.0) ---

// OPIDict describes an Open Prepress Interface dictionary (ISO 32000-1 §14.11.7,
// Tables 367–369) attached to an Image or Form XObject.
type OPIDict struct {
	// Version is "1.3" or "2.0" (default "2.0").
	Version    string
	File       string     // /F external high-resolution file name
	MainImage  string     // /MainImage (OPI 2.0)
	Size       [2]float64 // /Size [width height]
	CropRect   [4]float64 // /CropRect [left top right bottom]
	CropFixed  [4]float64 // /CropFixed [left top right bottom]
	Position   [8]float64 // /Position [llx lly ulx uly urx ury lrx lry] (OPI 1.3)
	Resolution [2]float64 // /Resolution [horiz vert] (OPI 1.3)
	Overprint  bool       // /Overprint
	Inks       string     // /Inks name (e.g. "full_color", "monochrome")
}

func (o OPIDict) toVersionDict() Dict {
	ver := o.Version
	if ver != "1.3" {
		ver = "2.0"
	}
	inner := Dict{
		"Type":    Name("OPI"),
		"Version": 2.0,
		"F":       String(textStringBytes(o.File)),
	}
	if ver == "1.3" {
		inner["Version"] = 1.3
	}
	if o.MainImage != "" {
		inner["MainImage"] = String(textStringBytes(o.MainImage))
	}
	if o.Size[0] != 0 || o.Size[1] != 0 {
		inner["Size"] = Array{o.Size[0], o.Size[1]}
	}
	if o.CropRect != [4]float64{} {
		inner["CropRect"] = Array{o.CropRect[0], o.CropRect[1], o.CropRect[2], o.CropRect[3]}
	}
	if o.CropFixed != [4]float64{} {
		inner["CropFixed"] = Array{o.CropFixed[0], o.CropFixed[1], o.CropFixed[2], o.CropFixed[3]}
	}
	if o.Position != [8]float64{} {
		arr := make(Array, 8)
		for i, v := range o.Position {
			arr[i] = v
		}
		inner["Position"] = arr
	}
	if o.Resolution[0] != 0 || o.Resolution[1] != 0 {
		inner["Resolution"] = Array{o.Resolution[0], o.Resolution[1]}
	}
	if o.Overprint {
		inner["Overprint"] = true
	}
	if o.Inks != "" {
		inner["Inks"] = Name(o.Inks)
	}
	return Dict{Name(ver): inner}
}

// SetImageOPI attaches an Open Prepress Interface (/OPI) version dictionary
// (ISO 32000-1 §14.11.7) to an Image registered on this document.
func (d *Document) SetImageOPI(img *Image, opi OPIDict) error {
	if img == nil || img.index < 0 || img.index >= len(d.images) {
		return errors.New("gopdf: image does not belong to this document")
	}
	if opi.File == "" {
		return errors.New("gopdf: OPI dictionary requires a non-empty File")
	}
	cp := opi
	d.images[img.index].opi = &cp
	return nil
}

// OPI returns the Open Prepress Interface dictionary (/OPI, ISO 32000-1
// §14.11.7) attached to this image XObject, or nil if absent.
func (im ImageRef) OPI() *OPIDict {
	if im.r == nil || im.stream == nil {
		return nil
	}
	verDict, ok := im.r.resolve(im.stream.dict["OPI"]).(Dict)
	if !ok || len(verDict) == 0 {
		return nil
	}
	keys := make([]string, 0, len(verDict))
	for k := range verDict {
		keys = append(keys, string(k))
	}
	sort.Strings(keys)
	for _, ver := range keys {
		inner, ok := im.r.resolve(verDict[Name(ver)]).(Dict)
		if !ok {
			continue
		}
		o := &OPIDict{Version: ver}
		switch fv := im.r.resolve(inner["F"]).(type) {
		case String:
			o.File = decodeTextString(fv)
		case Dict:
			if uf, ok := im.r.resolve(fv["UF"]).(String); ok {
				o.File = decodeTextString(uf)
			} else if fs, ok := im.r.resolve(fv["F"]).(String); ok {
				o.File = decodeTextString(fs)
			}
		}
		if mi, ok := im.r.resolve(inner["MainImage"]).(String); ok {
			o.MainImage = decodeTextString(mi)
		}
		if sz := floatArray(im.r, inner["Size"]); len(sz) >= 2 {
			o.Size = [2]float64{sz[0], sz[1]}
		}
		if cr := floatArray(im.r, inner["CropRect"]); len(cr) >= 4 {
			o.CropRect = [4]float64{cr[0], cr[1], cr[2], cr[3]}
		}
		if cf := floatArray(im.r, inner["CropFixed"]); len(cf) >= 4 {
			o.CropFixed = [4]float64{cf[0], cf[1], cf[2], cf[3]}
		}
		if pos := floatArray(im.r, inner["Position"]); len(pos) >= 8 {
			copy(o.Position[:], pos)
		}
		if res := floatArray(im.r, inner["Resolution"]); len(res) >= 2 {
			o.Resolution = [2]float64{res[0], res[1]}
		}
		o.Overprint, _ = im.r.resolve(inner["Overprint"]).(bool)
		if inks, ok := im.r.resolve(inner["Inks"]).(Name); ok {
			o.Inks = string(inks)
		}
		return o
	}
	return nil
}
