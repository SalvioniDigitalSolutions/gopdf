package gopdf

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Multimedia, Sounds, Movies, Alternate Presentations, 3D Artwork, and PDF 2.0
// RichMedia dictionaries (ISO 32000-1 §13.2–13.6, ISO 32000-2 §13.6–13.7).
//
// All structures are strictly passive typed PDF objects handled 100% locally
// offline: gopdf never executes media playback, scripts, or network I/O.

// --- 13.2 Renditions & Media Clips ---

// MediaPlayParams holds media rendition playback parameters (/P /BE, Table 279).
type MediaPlayParams struct {
	Volume      int     // 0..100 (/V)
	AutoPlay    bool    // /A
	RepeatCount float64 // /D /RC (0 = once, <0 = infinite)
}

// MediaClip describes a Media Clip Data (/MCD) or Section (/MCS) dictionary
// (ISO 32000-1 §13.2.4).
type MediaClip struct {
	// Subtype is "MCD" (media clip data, default) or "MCS" (media clip section).
	Subtype  string
	Name     string // /N
	MIMEType string // /CT
	File     string // /D file name
	Data     []byte // optional embedded media stream bytes
}

// Rendition describes a Media Rendition (/MR) or Selector Rendition (/SR)
// dictionary (ISO 32000-1 §13.2.3, Table 269).
type Rendition struct {
	// Type is "MR" (media rendition, default) or "SR" (selector rendition).
	Type          string
	Name          string           // /N
	Clip          *MediaClip       // /C (for MR)
	PlayParams    *MediaPlayParams // /P (for MR)
	SubRenditions []Rendition      // /R (for SR)
}

type namedRendition struct {
	key string
	ren Rendition
}

// AddRendition registers a rendition in the document catalog's
// /Names /Renditions name tree (ISO 32000-1 §13.2.3).
func (d *Document) AddRendition(key string, ren Rendition) error {
	if key == "" {
		return errors.New("gopdf: rendition requires a non-empty key")
	}
	d.renditions = append(d.renditions, namedRendition{key: key, ren: ren})
	return nil
}

func (d *Document) buildRenditionDict(ren Rendition, depth int) Dict {
	if depth > 6 {
		return Dict{"Type": Name("Rendition"), "S": Name("MR")}
	}
	tp := ren.Type
	if tp == "" {
		tp = "MR"
	}
	out := Dict{"Type": Name("Rendition"), "S": Name(tp)}
	if ren.Name != "" {
		out["N"] = String(textStringBytes(ren.Name))
	}
	if tp == "SR" {
		arr := make(Array, 0, len(ren.SubRenditions))
		for _, sub := range ren.SubRenditions {
			arr = append(arr, d.buildRenditionDict(sub, depth+1))
		}
		out["R"] = arr
		return out
	}
	if ren.Clip != nil {
		sub := ren.Clip.Subtype
		if sub == "" {
			sub = "MCD"
		}
		cd := Dict{"Type": Name("MediaClip"), "S": Name(sub)}
		if ren.Clip.Name != "" {
			cd["N"] = String(textStringBytes(ren.Clip.Name))
		}
		if ren.Clip.MIMEType != "" {
			cd["CT"] = String(ren.Clip.MIMEType)
		}
		if ren.Clip.File != "" || len(ren.Clip.Data) > 0 {
			fn := ren.Clip.File
			if fn == "" {
				fn = "media.bin"
			}
			fs := Dict{
				"Type": Name("Filespec"),
				"F":    String(textStringBytes(fn)),
				"UF":   String(textStringBytes(fn)),
			}
			if len(ren.Clip.Data) > 0 {
				stmRef := rawRef(len(d.raw))
				stmDict := Dict{"Type": Name("EmbeddedFile"), "Params": Dict{"Size": int64(len(ren.Clip.Data))}}
				if ren.Clip.MIMEType != "" {
					stmDict["Subtype"] = Name(ren.Clip.MIMEType)
				}
				d.raw = append(d.raw, &rawStream{dict: stmDict, data: append([]byte(nil), ren.Clip.Data...)})
				fs["EF"] = Dict{"F": stmRef, "UF": stmRef}
			}
			fsRef := rawRef(len(d.raw))
			d.raw = append(d.raw, fs)
			cd["D"] = fsRef
		}
		out["C"] = cd
	}
	if ren.PlayParams != nil {
		be := Dict{}
		if ren.PlayParams.Volume > 0 {
			be["V"] = int64(ren.PlayParams.Volume)
		}
		if ren.PlayParams.AutoPlay {
			be["A"] = true
		}
		if ren.PlayParams.RepeatCount != 0 {
			be["RC"] = ren.PlayParams.RepeatCount
		}
		out["P"] = Dict{"Type": Name("MediaPlayParams"), "BE": be}
	}
	return out
}

func (d *Document) buildRenditionsTree() any {
	if len(d.renditions) == 0 {
		return nil
	}
	type encodedRendition struct {
		keyBytes []byte
		ren      Rendition
	}
	dedup := make(map[string]int, len(d.renditions))
	items := make([]encodedRendition, 0, len(d.renditions))
	for _, it := range d.renditions {
		kb := textStringBytes(it.key)
		ks := string(kb)
		if idx, exists := dedup[ks]; exists {
			items[idx].ren = it.ren
			continue
		}
		dedup[ks] = len(items)
		items = append(items, encodedRendition{keyBytes: kb, ren: it.ren})
	}
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].keyBytes, items[j].keyBytes) < 0 })
	flat := make(Array, 0, len(items)*2)
	for _, it := range items {
		rd := d.buildRenditionDict(it.ren, 0)
		ref := rawRef(len(d.raw))
		d.raw = append(d.raw, rd)
		flat = append(flat, String(it.keyBytes), ref)
	}
	tree := rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{"Names": flat})
	return tree
}

const maxRenditionNodes = 512

func parseRenditionDict(r *Reader, v any, depth int, visited map[Ref]bool, budget *int) (Rendition, bool) {
	if depth > 6 || r == nil || budget == nil || *budget <= 0 {
		return Rendition{}, false
	}
	if ref, ok := v.(Ref); ok {
		if visited[ref] {
			return Rendition{}, false
		}
		visited[ref] = true
	}
	*budget--
	d, ok := r.resolve(v).(Dict)
	if !ok {
		return Rendition{}, false
	}
	var ren Rendition
	if s, ok := r.resolve(d["S"]).(Name); ok {
		ren.Type = string(s)
	}
	if n, ok := r.resolve(d["N"]).(String); ok {
		ren.Name = decodeTextString(n)
	}
	if ren.Type == "SR" {
		for _, sub := range arrayOf(r, d["R"]) {
			if *budget <= 0 {
				break
			}
			if sr, ok := parseRenditionDict(r, sub, depth+1, visited, budget); ok {
				ren.SubRenditions = append(ren.SubRenditions, sr)
			}
		}
		return ren, true
	}
	if cd, ok := r.resolve(d["C"]).(Dict); ok {
		clip := &MediaClip{}
		if s, ok := r.resolve(cd["S"]).(Name); ok {
			clip.Subtype = string(s)
		}
		if n, ok := r.resolve(cd["N"]).(String); ok {
			clip.Name = decodeTextString(n)
		}
		if ct, ok := r.resolve(cd["CT"]).(String); ok {
			clip.MIMEType = decodeTextString(ct)
		}
		if fs, ok := r.resolve(cd["D"]).(Dict); ok {
			if uf, ok := r.resolve(fs["UF"]).(String); ok {
				clip.File = decodeTextString(uf)
			} else if f, ok := r.resolve(fs["F"]).(String); ok {
				clip.File = decodeTextString(f)
			}
			if ef, ok := r.resolve(fs["EF"]).(Dict); ok {
				if stm, ok := r.resolve(ef["F"]).(*rawStream); ok {
					clip.Data, _ = r.decodeStream(stm.dict, stm.data)
				}
			}
		}
		ren.Clip = clip
	}
	if pp, ok := r.resolve(d["P"]).(Dict); ok {
		be, _ := r.resolve(pp["BE"]).(Dict)
		if be == nil {
			be, _ = r.resolve(pp["MH"]).(Dict)
		}
		if be != nil {
			mp := &MediaPlayParams{}
			mp.Volume, _ = toInt(r.resolve(be["V"]))
			mp.AutoPlay, _ = r.resolve(be["A"]).(bool)
			mp.RepeatCount, _ = toFloat(r.resolve(be["RC"]))
			ren.PlayParams = mp
		}
	}
	return ren, true
}

// Renditions returns the document's /Names /Renditions name tree entries
// (ISO 32000-1 §13.2.3).
func (r *Reader) Renditions() map[string]Rendition {
	names, ok := r.resolve(r.Catalog()["Names"]).(Dict)
	if !ok {
		return nil
	}
	entries := r.nameTree(names["Renditions"], 0)
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]Rendition, len(entries))
	budget := maxRenditionNodes
	for _, e := range entries {
		if budget <= 0 {
			break
		}
		if ren, ok := parseRenditionDict(r, e.value, 0, make(map[Ref]bool), &budget); ok {
			out[e.key] = ren
		}
	}
	return out
}

// AddScreenAnnotation adds a Screen annotation (ISO 32000-1 §12.5.6.18) with
// an optional title and action (such as a Rendition action).
func (p *Page) AddScreenAnnotation(x, y, w, h float64, title string, action *Action, opts NoteOptions) {
	rect := p.pdfRect(x, y, w, h)
	c := opts.Color
	if c == (Color{}) {
		c = RGB(40, 90, 160)
	}
	d := annotBase(AnnotScreen, rect, title, opts, c)
	if title != "" {
		d["T"] = String(textStringBytes(title))
	}
	p.annots = append(p.annots, &pendingAnnot{
		dict:   d,
		bbox:   [4]float64{0, 0, w, h},
		action: cloneActionWithDoc(action, p.doc),
		aa:     cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:    p.doc,
	})
}

// --- 13.3 Sounds & 13.4 Movies ---

// SoundObject describes a PDF sound stream (ISO 32000-1 §13.3, Table 293).
type SoundObject struct {
	SamplingRate  float64 // /R in Hz (e.g. 44100)
	Channels      int     // /C (1=mono, 2=stereo; default 1)
	BitsPerSample int     // /B (8 or 16; default 8)
	Encoding      string  // /E ("Raw", "Signed", "muLaw", "ALaw"; default "Raw")
	Description   string  // optional /Contents
	Data          []byte
}

// SoundAnnotation describes a Sound annotation read from a page.
type SoundAnnotation struct {
	Page     int
	Rect     [4]float64
	Contents string
	Icon     string
	Sound    SoundObject
}

// AddSoundAnnotation embeds a Sound stream and adds a Sound annotation
// (ISO 32000-1 §12.5.6.15, §13.3) to the page.
func (p *Page) AddSoundAnnotation(x, y, w, h float64, sound SoundObject, opts NoteOptions) error {
	if sound.SamplingRate <= 0 {
		return errors.New("gopdf: sound requires positive SamplingRate")
	}
	ch := sound.Channels
	if ch <= 0 {
		ch = 1
	}
	bps := sound.BitsPerSample
	if bps <= 0 {
		bps = 8
	}
	enc := sound.Encoding
	if enc == "" {
		enc = "Raw"
	}
	sndRef := rawRef(len(p.doc.raw))
	p.doc.raw = append(p.doc.raw, &rawStream{
		dict: Dict{
			"Type": Name("Sound"),
			"R":    sound.SamplingRate,
			"C":    int64(ch),
			"B":    int64(bps),
			"E":    Name(enc),
		},
		data: append([]byte(nil), sound.Data...),
	})
	rect := p.pdfRect(x, y, w, h)
	d := annotBase(AnnotSound, rect, sound.Description, opts, opts.Color)
	d["Sound"] = sndRef
	d["Name"] = Name("Speaker")
	p.annots = append(p.annots, &pendingAnnot{
		dict: d,
		bbox: [4]float64{0, 0, w, h},
		aa:   cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:  p.doc,
	})
	return nil
}

// PageSounds returns all Sound annotations and their decoded audio data on the
// 0-based page.
func (r *Reader) PageSounds(page int) ([]SoundAnnotation, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	arr, _ := r.resolve(r.pages[page].dict["Annots"]).(Array)
	var out []SoundAnnotation
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok || r.resolve(d["Subtype"]) != Name("Sound") {
			continue
		}
		sa := SoundAnnotation{
			Page: page,
			Rect: topLeftRect(r, rectOf(r, d["Rect"]), page),
		}
		if s, ok := r.resolve(d["Contents"]).(String); ok {
			sa.Contents = decodeTextString(s)
		}
		if n, ok := r.resolve(d["Name"]).(Name); ok {
			sa.Icon = string(n)
		}
		if stm, ok := r.resolve(d["Sound"]).(*rawStream); ok {
			sa.Sound.SamplingRate, _ = toFloat(r.resolve(stm.dict["R"]))
			sa.Sound.Channels = 1
			if c, ok := toInt(r.resolve(stm.dict["C"])); ok && c > 0 {
				sa.Sound.Channels = c
			}
			sa.Sound.BitsPerSample = 8
			if b, ok := toInt(r.resolve(stm.dict["B"])); ok && b > 0 {
				sa.Sound.BitsPerSample = b
			}
			sa.Sound.Encoding = "Raw"
			if e, ok := r.resolve(stm.dict["E"]).(Name); ok {
				sa.Sound.Encoding = string(e)
			}
			sa.Sound.Data, _ = r.decodeStream(stm.dict, stm.data)
		}
		out = append(out, sa)
	}
	return out, nil
}

// MovieObject describes a Movie dictionary and optional activation settings
// (ISO 32000-1 §13.4, Tables 295–296).
type MovieObject struct {
	Title        string
	File         string // /F
	Aspect       [2]int // /Aspect [width height]
	Rotate       int    // /Rotate
	Poster       bool   // /Poster
	ShowControls bool   // /A /ShowControls
	Mode         string // /A /Mode ("Once", "Open", "Repeat", "Palindrome")
	Rate         float64
	Volume       float64
}

// MovieAnnotation describes a Movie annotation read from a page.
type MovieAnnotation struct {
	Page  int
	Rect  [4]float64
	Movie MovieObject
}

// AddMovieAnnotation adds a Movie annotation (ISO 32000-1 §12.5.6.16, §13.4).
func (p *Page) AddMovieAnnotation(x, y, w, h float64, movie MovieObject, opts NoteOptions) error {
	if movie.File == "" {
		return errors.New("gopdf: movie requires a non-empty File")
	}
	md := Dict{"F": String(textStringBytes(movie.File))}
	if movie.Aspect[0] > 0 && movie.Aspect[1] > 0 {
		md["Aspect"] = Array{int64(movie.Aspect[0]), int64(movie.Aspect[1])}
	}
	if movie.Rotate != 0 {
		md["Rotate"] = int64(movie.Rotate)
	}
	if movie.Poster {
		md["Poster"] = true
	}
	act := Dict{}
	if movie.ShowControls {
		act["ShowControls"] = true
	}
	if movie.Mode != "" {
		act["Mode"] = Name(movie.Mode)
	}
	if movie.Rate != 0 {
		act["Rate"] = movie.Rate
	}
	if movie.Volume != 0 {
		act["Volume"] = movie.Volume
	}
	rect := p.pdfRect(x, y, w, h)
	d := annotBase(AnnotMovie, rect, movie.Title, opts, opts.Color)
	if movie.Title != "" {
		d["T"] = String(textStringBytes(movie.Title))
	}
	d["Movie"] = md
	if len(act) > 0 {
		d["A"] = act
	}
	p.annots = append(p.annots, &pendingAnnot{
		dict: d,
		bbox: [4]float64{0, 0, w, h},
		aa:   cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:  p.doc,
	})
	return nil
}

// PageMovies returns all Movie annotations on the 0-based page.
func (r *Reader) PageMovies(page int) ([]MovieAnnotation, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	arr, _ := r.resolve(r.pages[page].dict["Annots"]).(Array)
	var out []MovieAnnotation
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok || r.resolve(d["Subtype"]) != Name("Movie") {
			continue
		}
		ma := MovieAnnotation{
			Page: page,
			Rect: topLeftRect(r, rectOf(r, d["Rect"]), page),
		}
		if t, ok := r.resolve(d["T"]).(String); ok {
			ma.Movie.Title = decodeTextString(t)
		}
		if md, ok := r.resolve(d["Movie"]).(Dict); ok {
			switch fv := r.resolve(md["F"]).(type) {
			case String:
				ma.Movie.File = decodeTextString(fv)
			case Dict:
				if uf, ok := r.resolve(fv["UF"]).(String); ok {
					ma.Movie.File = decodeTextString(uf)
				} else if fs, ok := r.resolve(fv["F"]).(String); ok {
					ma.Movie.File = decodeTextString(fs)
				}
			}
			if asp := floatArray(r, md["Aspect"]); len(asp) >= 2 &&
				!math.IsNaN(asp[0]) && !math.IsInf(asp[0], 0) &&
				!math.IsNaN(asp[1]) && !math.IsInf(asp[1], 0) {
				ma.Movie.Aspect = [2]int{int(asp[0]), int(asp[1])}
			}
			ma.Movie.Rotate, _ = toInt(r.resolve(md["Rotate"]))
			ma.Movie.Poster, _ = r.resolve(md["Poster"]).(bool)
		}
		if act, ok := r.resolve(d["A"]).(Dict); ok {
			ma.Movie.ShowControls, _ = r.resolve(act["ShowControls"]).(bool)
			if m, ok := r.resolve(act["Mode"]).(Name); ok {
				ma.Movie.Mode = string(m)
			}
			ma.Movie.Rate, _ = toFloat(r.resolve(act["Rate"]))
			ma.Movie.Volume, _ = toFloat(r.resolve(act["Volume"]))
		}
		out = append(out, ma)
	}
	return out, nil
}

// --- 13.5 Alternate Presentations ---

// AlternatePresentation describes a catalog /Names /AlternatePresentations
// entry (ISO 32000-1 §13.5, Table 297).
type AlternatePresentation struct {
	Type        string // /Type (typically "SlideShow")
	Subtype     string // /Subtype MIME type (e.g. "image/jpeg")
	Resources   []string
	AutoAdvance bool
	Loop        bool
}

type namedAltPres struct {
	key string
	ap  AlternatePresentation
}

// AddAlternatePresentation adds an entry to /Names /AlternatePresentations
// (ISO 32000-1 §13.5).
func (d *Document) AddAlternatePresentation(key string, ap AlternatePresentation) error {
	if key == "" {
		return errors.New("gopdf: alternate presentation requires a non-empty key")
	}
	d.altPresentations = append(d.altPresentations, namedAltPres{key: key, ap: ap})
	return nil
}

func (d *Document) buildAltPresentationsTree() any {
	if len(d.altPresentations) == 0 {
		return nil
	}
	type encodedAltPres struct {
		keyBytes []byte
		ap       AlternatePresentation
	}
	dedup := make(map[string]int, len(d.altPresentations))
	items := make([]encodedAltPres, 0, len(d.altPresentations))
	for _, it := range d.altPresentations {
		kb := textStringBytes(it.key)
		ks := string(kb)
		if idx, exists := dedup[ks]; exists {
			items[idx].ap = it.ap
			continue
		}
		dedup[ks] = len(items)
		items = append(items, encodedAltPres{keyBytes: kb, ap: it.ap})
	}
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].keyBytes, items[j].keyBytes) < 0 })
	flat := make(Array, 0, len(items)*2)
	for _, it := range items {
		tp := it.ap.Type
		if tp == "" {
			tp = "SlideShow"
		}
		dict := Dict{"Type": Name(tp)}
		if it.ap.Subtype != "" {
			dict["Subtype"] = Name(it.ap.Subtype)
		}
		if len(it.ap.Resources) > 0 {
			var startRes []byte
			resDedup := make(map[string]struct{}, len(it.ap.Resources))
			resKeys := make([][]byte, 0, len(it.ap.Resources))
			for _, rn := range it.ap.Resources {
				if rn == "" {
					continue
				}
				kb := textStringBytes(rn)
				if startRes == nil {
					startRes = kb
				}
				ks := string(kb)
				if _, exists := resDedup[ks]; exists {
					continue
				}
				resDedup[ks] = struct{}{}
				resKeys = append(resKeys, kb)
			}
			sort.Slice(resKeys, func(i, j int) bool { return bytes.Compare(resKeys[i], resKeys[j]) < 0 })
			if len(resKeys) > 0 {
				resNames := make(Array, 0, len(resKeys)*2)
				for _, kb := range resKeys {
					fsRef := rawRef(len(d.raw))
					d.raw = append(d.raw, Dict{
						"Type": Name("Filespec"),
						"F":    String(kb),
						"UF":   String(kb),
					})
					resNames = append(resNames, String(kb), fsRef)
				}
				resTreeRef := rawRef(len(d.raw))
				d.raw = append(d.raw, Dict{"Names": resNames})
				dict["Resources"] = resTreeRef
				dict["StartResource"] = String(startRes)
			}
		}
		if it.ap.AutoAdvance {
			dict["AutoAdvance"] = true
		}
		if it.ap.Loop {
			dict["Loop"] = true
		}
		ref := rawRef(len(d.raw))
		d.raw = append(d.raw, dict)
		flat = append(flat, String(it.keyBytes), ref)
	}
	tree := rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{"Names": flat})
	return tree
}

// AlternatePresentations reads /Names /AlternatePresentations entries from the
// document catalog (ISO 32000-1 §13.5).
func (r *Reader) AlternatePresentations() map[string]AlternatePresentation {
	names, ok := r.resolve(r.Catalog()["Names"]).(Dict)
	if !ok {
		return nil
	}
	entries := r.nameTree(names["AlternatePresentations"], 0)
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]AlternatePresentation, len(entries))
	for _, e := range entries {
		d, ok := r.resolve(e.value).(Dict)
		if !ok {
			continue
		}
		var ap AlternatePresentation
		if tp, ok := r.resolve(d["Type"]).(Name); ok {
			ap.Type = string(tp)
		}
		if sub, ok := r.resolve(d["Subtype"]).(Name); ok {
			ap.Subtype = string(sub)
		}
		for _, re := range r.nameTree(d["Resources"], 0) {
			ap.Resources = append(ap.Resources, re.key)
		}
		ap.AutoAdvance, _ = r.resolve(d["AutoAdvance"]).(bool)
		ap.Loop, _ = r.resolve(d["Loop"]).(bool)
		out[e.key] = ap
	}
	return out
}

// --- 13.6 3D Artwork (U3D / PRC + Views + PDF 2.0 3D Measurement) ---

// View3D describes one 3D view dictionary (/3DView, ISO 32000-1 §13.6.4,
// ISO 32000-2 §13.6.4).
type View3D struct {
	ExternalName     string        // /XN
	InternalName     string        // /IN
	CameraToWorld    [12]float64   // /C2W 3x4 affine camera matrix
	HasCameraMatrix  bool          // true when CameraToWorld is populated
	CameraOriginDist float64       // /CO
	LightingScheme   string        // /LS /Subtype (e.g. "Artwork", "White", "Day", "CAD")
	BackgroundColor  *Color        // /BG /C
	Measurements     []MeasureDict // PDF 2.0 3D measurements (/MA)
}

// Artwork3D describes a 3D artwork stream (/3DD) and its annotation metadata
// (ISO 32000-1 §13.6).
type Artwork3D struct {
	// Subtype is "U3D" (default) or "PRC" (ISO 32000-2).
	Subtype        string
	Description    string // optional /Contents
	Data           []byte
	Views          []View3D
	DefaultView    string // /3DV external name (or first view if empty)
	Interactive    bool   // /3DI
	ActivationWhen string // /3DA /A: "PO", "PV", or "XA"
}

// Annotation3D describes a 3D annotation read from a page.
type Annotation3D struct {
	Page     int
	Rect     [4]float64
	Contents string
	Artwork  Artwork3D
}

// Add3DAnnotation embeds a 3D stream (U3D or PRC) and adds a 3D annotation
// (ISO 32000-1 §12.5.6.24, §13.6) to the page.
func (p *Page) Add3DAnnotation(x, y, w, h float64, art Artwork3D, opts NoteOptions) error {
	if len(art.Data) == 0 {
		return errors.New("gopdf: 3D artwork requires non-empty stream data")
	}
	sub := art.Subtype
	if sub == "" {
		sub = "U3D"
	}
	stmDict := Dict{
		"Type":    Name("3D"),
		"Subtype": Name(sub),
	}
	var va Array
	for _, v := range art.Views {
		vd := Dict{"Type": Name("3DView")}
		if v.ExternalName != "" {
			vd["XN"] = String(textStringBytes(v.ExternalName))
		}
		if v.InternalName != "" {
			vd["IN"] = String(textStringBytes(v.InternalName))
		}
		if v.HasCameraMatrix {
			vd["MS"] = Name("M")
			c2w := make(Array, 12)
			for i, f := range v.CameraToWorld {
				c2w[i] = f
			}
			vd["C2W"] = c2w
		}
		if v.CameraOriginDist != 0 {
			vd["CO"] = v.CameraOriginDist
		}
		if v.LightingScheme != "" {
			vd["LS"] = Dict{"Type": Name("3DLightingScheme"), "Subtype": Name(v.LightingScheme)}
		}
		if v.BackgroundColor != nil {
			vd["BG"] = Dict{
				"Type": Name("3DBG"),
				"CS":   Name("DeviceRGB"),
				"C":    Array{float64(v.BackgroundColor.R) / 255, float64(v.BackgroundColor.G) / 255, float64(v.BackgroundColor.B) / 255},
			}
		}
		if len(v.Measurements) > 0 {
			ma := make(Array, len(v.Measurements))
			for i, m := range v.Measurements {
				if m.Subtype == "" {
					m.Subtype = "3D"
				}
				ma[i] = m.toDict()
			}
			vd["MA"] = ma
		}
		va = append(va, vd)
	}
	if len(va) > 0 {
		stmDict["VA"] = va
	}
	stmRef := rawRef(len(p.doc.raw))
	p.doc.raw = append(p.doc.raw, &rawStream{dict: stmDict, data: append([]byte(nil), art.Data...)})

	rect := p.pdfRect(x, y, w, h)
	d := annotBase(Annot3D, rect, art.Description, opts, opts.Color)
	d["3DD"] = stmRef
	if art.DefaultView != "" {
		d["3DV"] = String(textStringBytes(art.DefaultView))
	} else if len(art.Views) > 0 {
		d["3DV"] = Name("F")
	}
	if art.Interactive {
		d["3DI"] = true
	}
	if art.ActivationWhen != "" {
		d["3DA"] = Dict{"A": Name(art.ActivationWhen)}
	}
	p.annots = append(p.annots, &pendingAnnot{
		dict: d,
		bbox: [4]float64{0, 0, w, h},
		aa:   cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:  p.doc,
	})
	return nil
}

// Page3DAnnotations returns all 3D annotations, decoded 3D streams, views, and
// PDF 2.0 3D measurements on the 0-based page.
func (r *Reader) Page3DAnnotations(page int) ([]Annotation3D, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	arr, _ := r.resolve(r.pages[page].dict["Annots"]).(Array)
	var out []Annotation3D
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok || r.resolve(d["Subtype"]) != Name("3D") {
			continue
		}
		a := Annotation3D{
			Page: page,
			Rect: topLeftRect(r, rectOf(r, d["Rect"]), page),
		}
		if s, ok := r.resolve(d["Contents"]).(String); ok {
			a.Contents = decodeTextString(s)
		}
		if dv, ok := r.resolve(d["3DV"]).(String); ok {
			a.Artwork.DefaultView = decodeTextString(dv)
		} else if dvn, ok := r.resolve(d["3DV"]).(Name); ok {
			a.Artwork.DefaultView = string(dvn)
		}
		a.Artwork.Interactive, _ = r.resolve(d["3DI"]).(bool)
		if act, ok := r.resolve(d["3DA"]).(Dict); ok {
			if aw, ok := r.resolve(act["A"]).(Name); ok {
				a.Artwork.ActivationWhen = string(aw)
			}
		}
		if stm, ok := r.resolve(d["3DD"]).(*rawStream); ok {
			if sub, ok := r.resolve(stm.dict["Subtype"]).(Name); ok {
				a.Artwork.Subtype = string(sub)
			}
			a.Artwork.Data, _ = r.decodeStream(stm.dict, stm.data)
			for _, ve := range arrayOf(r, stm.dict["VA"]) {
				vd, ok := r.resolve(ve).(Dict)
				if !ok {
					continue
				}
				var v View3D
				if xn, ok := r.resolve(vd["XN"]).(String); ok {
					v.ExternalName = decodeTextString(xn)
				}
				if in, ok := r.resolve(vd["IN"]).(String); ok {
					v.InternalName = decodeTextString(in)
				}
				if c2w := floatArray(r, vd["C2W"]); len(c2w) == 12 {
					copy(v.CameraToWorld[:], c2w)
					v.HasCameraMatrix = true
				}
				v.CameraOriginDist, _ = toFloat(r.resolve(vd["CO"]))
				if ls, ok := r.resolve(vd["LS"]).(Dict); ok {
					if s, ok := r.resolve(ls["Subtype"]).(Name); ok {
						v.LightingScheme = string(s)
					}
				}
				if bg, ok := r.resolve(vd["BG"]).(Dict); ok {
					v.BackgroundColor = colorFromArray(r, bg["C"])
				}
				for _, me := range arrayOf(r, vd["MA"]) {
					if md := parseMeasureDict(r, me); md != nil {
						v.Measurements = append(v.Measurements, *md)
					}
				}
				a.Artwork.Views = append(a.Artwork.Views, v)
			}
		}
		out = append(out, a)
	}
	return out, nil
}

// --- PDF 2.0 RichMedia Annotations (ISO 32000-2 §12.5.6.25, §13.7) ---

// RichMediaAsset is one embedded file asset inside a RichMediaContent /Assets
// name tree.
type RichMediaAsset struct {
	Name string
	Data []byte
}

// RichMediaConfig describes one RichMediaConfiguration and its primary instance.
type RichMediaConfig struct {
	Name      string
	Subtype   string // "Video", "Sound", "3D", "Flash"
	AssetName string
}

// RichMedia describes a PDF 2.0 RichMedia annotation's content and settings.
type RichMedia struct {
	Description         string // optional /Contents
	Assets              []RichMediaAsset
	Configurations      []RichMediaConfig
	ActivateCondition   string // "PO", "PV", "XA"
	DeactivateCondition string // "PC", "PI", "XD"
}

// RichMediaAnnotation describes a RichMedia annotation read from a page.
type RichMediaAnnotation struct {
	Page      int
	Rect      [4]float64
	Contents  string
	RichMedia RichMedia
}

// AddRichMediaAnnotation adds a PDF 2.0 RichMedia annotation
// (ISO 32000-2 §12.5.6.25, §13.7) embedding its assets and configurations.
func (p *Page) AddRichMediaAnnotation(x, y, w, h float64, rm RichMedia, opts NoteOptions) error {
	if len(rm.Assets) == 0 {
		return errors.New("gopdf: RichMedia annotation requires at least one asset")
	}
	type encodedAsset struct {
		keyBytes []byte
		asset    RichMediaAsset
	}
	dedup := make(map[string]int, len(rm.Assets))
	assets := make([]encodedAsset, 0, len(rm.Assets))
	for _, a := range rm.Assets {
		if a.Name == "" {
			return errors.New("gopdf: RichMedia asset requires a non-empty Name")
		}
		kb := textStringBytes(a.Name)
		ks := string(kb)
		if idx, exists := dedup[ks]; exists {
			assets[idx].asset = a
			continue
		}
		dedup[ks] = len(assets)
		assets = append(assets, encodedAsset{keyBytes: kb, asset: a})
	}
	sort.Slice(assets, func(i, j int) bool { return bytes.Compare(assets[i].keyBytes, assets[j].keyBytes) < 0 })

	assetRefs := make(map[string]rawRef, len(assets))
	namesArr := make(Array, 0, len(assets)*2)
	for _, it := range assets {
		a := it.asset
		stmRef := rawRef(len(p.doc.raw))
		p.doc.raw = append(p.doc.raw, &rawStream{
			dict: Dict{"Type": Name("EmbeddedFile"), "Params": Dict{"Size": int64(len(a.Data))}},
			data: append([]byte(nil), a.Data...),
		})
		fsRef := rawRef(len(p.doc.raw))
		p.doc.raw = append(p.doc.raw, Dict{
			"Type": Name("Filespec"),
			"F":    String(it.keyBytes),
			"UF":   String(it.keyBytes),
			"EF":   Dict{"F": stmRef, "UF": stmRef},
		})
		assetRefs[a.Name] = fsRef
		namesArr = append(namesArr, String(it.keyBytes), fsRef)
	}
	assetsTreeRef := rawRef(len(p.doc.raw))
	p.doc.raw = append(p.doc.raw, Dict{"Names": namesArr})

	var cfgArr Array
	for _, cfg := range rm.Configurations {
		sub := cfg.Subtype
		if sub == "" {
			sub = "Video"
		}
		inst := Dict{"Type": Name("RichMediaInstance"), "Subtype": Name(sub)}
		if fsRef, ok := assetRefs[cfg.AssetName]; ok {
			inst["Asset"] = fsRef
		}
		instRef := rawRef(len(p.doc.raw))
		p.doc.raw = append(p.doc.raw, inst)

		cd := Dict{
			"Type":      Name("RichMediaConfiguration"),
			"Subtype":   Name(sub),
			"Instances": Array{instRef},
		}
		if cfg.Name != "" {
			cd["Name"] = String(textStringBytes(cfg.Name))
		}
		cfgRef := rawRef(len(p.doc.raw))
		p.doc.raw = append(p.doc.raw, cd)
		cfgArr = append(cfgArr, cfgRef)
	}

	contentDict := Dict{
		"Type":   Name("RichMediaContent"),
		"Assets": assetsTreeRef,
	}
	if len(cfgArr) > 0 {
		contentDict["Configurations"] = cfgArr
	}
	contentRef := rawRef(len(p.doc.raw))
	p.doc.raw = append(p.doc.raw, contentDict)

	settingsDict := Dict{"Type": Name("RichMediaSettings")}
	if rm.ActivateCondition != "" {
		settingsDict["Activation"] = Dict{"Type": Name("RichMediaActivation"), "Condition": Name(rm.ActivateCondition)}
	}
	if rm.DeactivateCondition != "" {
		settingsDict["Deactivation"] = Dict{"Type": Name("RichMediaDeactivation"), "Condition": Name(rm.DeactivateCondition)}
	}
	settingsRef := rawRef(len(p.doc.raw))
	p.doc.raw = append(p.doc.raw, settingsDict)

	rect := p.pdfRect(x, y, w, h)
	d := annotBase(AnnotRichMedia, rect, rm.Description, opts, opts.Color)
	d["RichMediaContent"] = contentRef
	d["RichMediaSettings"] = settingsRef
	p.annots = append(p.annots, &pendingAnnot{
		dict: d,
		bbox: [4]float64{0, 0, w, h},
		aa:   cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:  p.doc,
	})
	return nil
}

// PageRichMediaAnnotations returns all PDF 2.0 RichMedia annotations on the
// 0-based page, including decoded asset bytes and configurations.
func (r *Reader) PageRichMediaAnnotations(page int) ([]RichMediaAnnotation, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	arr, _ := r.resolve(r.pages[page].dict["Annots"]).(Array)
	var out []RichMediaAnnotation
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok || r.resolve(d["Subtype"]) != Name("RichMedia") {
			continue
		}
		rma := RichMediaAnnotation{
			Page: page,
			Rect: topLeftRect(r, rectOf(r, d["Rect"]), page),
		}
		if s, ok := r.resolve(d["Contents"]).(String); ok {
			rma.Contents = decodeTextString(s)
		}
		if content, ok := r.resolve(d["RichMediaContent"]).(Dict); ok {
			for _, e := range r.nameTree(content["Assets"], 0) {
				asset := RichMediaAsset{Name: e.key}
				if fs, ok := r.resolve(e.value).(Dict); ok {
					if ef, ok := r.resolve(fs["EF"]).(Dict); ok {
						if stm, ok := r.resolve(ef["F"]).(*rawStream); ok {
							asset.Data, _ = r.decodeStream(stm.dict, stm.data)
						}
					}
				}
				rma.RichMedia.Assets = append(rma.RichMedia.Assets, asset)
			}
			for _, ce := range arrayOf(r, content["Configurations"]) {
				cd, ok := r.resolve(ce).(Dict)
				if !ok {
					continue
				}
				var cfg RichMediaConfig
				if n, ok := r.resolve(cd["Name"]).(String); ok {
					cfg.Name = decodeTextString(n)
				}
				if sub, ok := r.resolve(cd["Subtype"]).(Name); ok {
					cfg.Subtype = string(sub)
				}
				if insts := arrayOf(r, cd["Instances"]); len(insts) > 0 {
					if inst, ok := r.resolve(insts[0]).(Dict); ok {
						if fs, ok := r.resolve(inst["Asset"]).(Dict); ok {
							if uf, ok := r.resolve(fs["UF"]).(String); ok {
								cfg.AssetName = decodeTextString(uf)
							} else if f, ok := r.resolve(fs["F"]).(String); ok {
								cfg.AssetName = decodeTextString(f)
							}
						}
					}
				}
				rma.RichMedia.Configurations = append(rma.RichMedia.Configurations, cfg)
			}
		}
		if settings, ok := r.resolve(d["RichMediaSettings"]).(Dict); ok {
			if act, ok := r.resolve(settings["Activation"]).(Dict); ok {
				if c, ok := r.resolve(act["Condition"]).(Name); ok {
					rma.RichMedia.ActivateCondition = string(c)
				}
			}
			if deact, ok := r.resolve(settings["Deactivation"]).(Dict); ok {
				if c, ok := r.resolve(deact["Condition"]).(Name); ok {
					rma.RichMedia.DeactivateCondition = string(c)
				}
			}
		}
		out = append(out, rma)
	}
	return out, nil
}
