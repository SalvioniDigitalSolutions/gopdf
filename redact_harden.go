package gopdf

import "strings"

// Closing the routes by which a redacted page stays readable.
//
// Scrubbing the pixels a word sits on is necessary and not sufficient. A
// PDF may carry a second copy of the same picture in more than one place,
// none of which is the image the page draws:
//
//   - /Thumb on a page is a small rendering of that page, made before the
//     redaction and showing everything it removed.
//   - /Alternates on an image offers other versions of it, typically a
//     higher-resolution original kept for print.
//   - /PieceInfo holds whatever the producing application wanted to keep,
//     which for a word processor can be the text it laid out.
//   - /Metadata on an image is the XMP the camera or editor wrote: GPS,
//     author, captions — none of it drawn, none of it detected.
//
// None of these is drawn, all of them travel with the file, and any of
// them will hand back what the redaction was for. They are dropped.

// leakRoutesOnPage are page entries that can hold a copy of the page as
// it was before redaction.
var leakRoutesOnPage = []Name{"Thumb", "PieceInfo", "AF"}

// leakRoutesOnImage are image entries that can hold another version of
// the same picture.
var leakRoutesOnImage = []Name{"Alternates", "Metadata", "AF"}

// stripLeakRoutes removes the entries that can carry an unredacted copy.
// It reports which it removed, so a caller can be told.
func stripLeakRoutes(d Dict, keys []Name) []string {
	var gone []string
	for _, k := range keys {
		if _, has := d[k]; has {
			delete(d, k)
			gone = append(gone, "/"+string(k))
		}
	}
	return gone
}

// allImageRefs returns every image the document still reaches, whether or
// not a page draws it.
//
// Verification walks these rather than the images on each page: a
// thumbnail or an alternate is exactly the copy that would be missed by
// looking only at what is drawn.
func allImageRefs(r *Reader) []ImageRef {
	rw := newRewriter(r)
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return nil
	}
	var out []ImageRef
	for num := range live {
		ref := r.refFor(num)
		stm, ok := r.resolve(ref).(*rawStream)
		if !ok {
			continue
		}
		if r.resolve(stm.dict["Subtype"]) != Name("Image") {
			continue
		}
		// Described in full: the check that reads these images for a
		// name that should be gone has to see the picture a viewer
		// shows, and at the wrong bit depth it sees noise and passes.
		img := r.describeImage(stm, ref)
		if img.Width > 0 && img.Height > 0 {
			out = append(out, img)
		}
	}
	return out
}

// hardenPage drops the leak routes from a page dictionary and records
// what went, so Marks can report it.
func (rd *Redactor) hardenPage(page int, pageDict Dict) {
	for _, what := range stripLeakRoutes(pageDict, leakRoutesOnPage) {
		rd.marks = append(rd.marks, RedactionMark{
			Kind: RedactCopy, Page: page,
			Text: what + " held a copy of the page as it was",
		})
	}
}

// describeLeaks summarises what was dropped, for a caller that wants to
// say so rather than read the marks.
func describeLeaks(marks []RedactionMark) string {
	var seen []string
	for _, m := range marks {
		if m.Kind == RedactCopy {
			seen = append(seen, m.Text)
		}
	}
	return strings.Join(seen, "; ")
}

// rwResolve resolves indirect references through rw.object so pending
// replacements are observed during graph hardening.
func rwResolve(rw *rewriter, v any) any {
	for depth := 0; depth < 16; depth++ {
		ref, ok := v.(Ref)
		if !ok {
			return v
		}
		obj, err := rw.object(ref.Num)
		if err != nil {
			return nil
		}
		v = obj
	}
	return v
}

// dropFilespecRW marks a file specification, its /EF embedded streams, and
// every /RF related-file stream (ISO 32000-1 §7.11.4.2) for removal.
func dropFilespecRW(rw *rewriter, v any) {
	if num := refNumOr(v); num != 0 {
		rw.drop[num] = true
	}
	spec, ok := rwResolve(rw, v).(Dict)
	if !ok {
		return
	}
	if num := refNumOr(spec["EF"]); num != 0 {
		rw.drop[num] = true
	}
	if ef, ok := rwResolve(rw, spec["EF"]).(Dict); ok {
		for _, k := range sortedKeys(ef) {
			if num := refNumOr(ef[k]); num != 0 {
				rw.drop[num] = true
			}
		}
	}
	if num := refNumOr(spec["RF"]); num != 0 {
		rw.drop[num] = true
	}
	if rf, ok := rwResolve(rw, spec["RF"]).(Dict); ok {
		for _, k := range sortedKeys(rf) {
			if num := refNumOr(rf[k]); num != 0 {
				rw.drop[num] = true
			}
			arr, ok := rwResolve(rw, rf[k]).(Array)
			if !ok {
				continue
			}
			for _, elem := range arr {
				if num := refNumOr(elem); num != 0 {
					rw.drop[num] = true
				}
			}
		}
	}
}

// dropAFValueRW marks an /AF entry (array of filespecs or single filespec)
// and all referenced file specifications and /EF + /RF streams for removal.
func dropAFValueRW(rw *rewriter, v any) {
	if num := refNumOr(v); num != 0 {
		rw.drop[num] = true
	}
	switch t := rwResolve(rw, v).(type) {
	case Array:
		for _, elem := range t {
			dropFilespecRW(rw, elem)
		}
	case Dict:
		dropFilespecRW(rw, v)
	}
}

// stripAFInValue removes /AF entries from v and every nested direct Dict,
// Array, or *rawStream, marking all referenced file specifications and
// embedded/related streams in rw.drop.
func stripAFInValue(rw *rewriter, v any, depth int) (any, bool) {
	if depth > maxCopyDepth {
		return v, false
	}
	switch t := v.(type) {
	case Dict:
		var out Dict
		if af, hasAF := t["AF"]; hasAF {
			dropAFValueRW(rw, af)
			out = cloneDict(t)
			delete(out, "AF")
		}
		for _, k := range sortedKeys(t) {
			if k == "AF" {
				continue
			}
			cp, ch := stripAFInValue(rw, t[k], depth+1)
			if !ch {
				continue
			}
			if out == nil {
				out = cloneDict(t)
			}
			out[k] = cp
		}
		if out == nil {
			return t, false
		}
		return out, true
	case Array:
		var out Array
		for i, elem := range t {
			cp, ch := stripAFInValue(rw, elem, depth+1)
			if !ch {
				continue
			}
			if out == nil {
				out = append(Array{}, t...)
			}
			out[i] = cp
		}
		if out == nil {
			return t, false
		}
		return out, true
	case *rawStream:
		d, ch := stripAFInValue(rw, t.dict, depth+1)
		if !ch {
			return t, false
		}
		nd, _ := d.(Dict)
		return &rawStream{dict: nd, data: t.data}, true
	}
	return v, false
}

// stripAssociatedFilesInGraph removes all PDF 2.0 /AF Associated Files entries
// across the entire reachable object graph (Catalog, Pages, StructTreeRoot /
// StructElem, XObjects, Annotations, marked-content Properties, etc.) and
// drops every referenced filespec and its /EF and /RF streams.
func stripAssociatedFilesInGraph(rw *rewriter) error {
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	for num := range live {
		obj, err := rw.object(num)
		if err != nil || obj == nil {
			continue
		}
		if out, changed := stripAFInValue(rw, obj, 0); changed {
			rw.replace[num] = out
		}
	}
	return nil
}

type embeddedStreamEntry struct {
	name   string
	stream *rawStream
}

// collectEmbeddedStreams walks the entire reachable object graph of r and
// returns every embedded, associated (/AF), and related (/RF) file stream.
func collectEmbeddedStreams(r *Reader) []embeddedStreamEntry {
	rw := newRewriter(r)
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return nil
	}
	seenStm := make(map[*rawStream]bool)
	var out []embeddedStreamEntry
	addStream := func(name string, stm *rawStream) {
		if stm == nil || seenStm[stm] {
			return
		}
		seenStm[stm] = true
		out = append(out, embeddedStreamEntry{name: name, stream: stm})
	}
	specName := func(spec Dict) string {
		for _, k := range []Name{"UF", "F"} {
			if s, ok := r.resolve(spec[k]).(String); ok {
				if name := decodeTextString(s); name != "" {
					return name
				}
			}
		}
		return ""
	}
	collectFilespec := func(v any) {
		spec, ok := r.resolve(v).(Dict)
		if !ok {
			return
		}
		base := specName(spec)
		if ef, ok := r.resolve(spec["EF"]).(Dict); ok {
			for _, k := range sortedKeys(ef) {
				if stm, ok := r.resolve(ef[k]).(*rawStream); ok {
					addStream(base, stm)
				}
			}
		}
		if rf, ok := r.resolve(spec["RF"]).(Dict); ok {
			for _, k := range sortedKeys(rf) {
				arr, ok := r.resolve(rf[k]).(Array)
				if !ok {
					continue
				}
				for i := 0; i < len(arr); i++ {
					if stm, ok := r.resolve(arr[i]).(*rawStream); ok {
						rfName := base
						if i > 0 {
							if s, ok := r.resolve(arr[i-1]).(String); ok {
								if n := decodeTextString(s); n != "" {
									rfName = n
								}
							}
						}
						addStream(rfName, stm)
					}
				}
			}
		}
	}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > maxCopyDepth {
			return
		}
		switch t := v.(type) {
		case Dict:
			if af, hasAF := t["AF"]; hasAF {
				switch afv := r.resolve(af).(type) {
				case Array:
					for _, elem := range afv {
						collectFilespec(elem)
					}
				case Dict:
					collectFilespec(afv)
				}
			}
			if r.resolve(t["Subtype"]) == Name("FileAttachment") && t["FS"] != nil {
				collectFilespec(t["FS"])
			}
			if r.resolve(t["Type"]) == Name("Filespec") || t["EF"] != nil || t["RF"] != nil {
				collectFilespec(t)
			}
			for _, k := range sortedKeys(t) {
				walk(t[k], depth+1)
			}
		case Array:
			for _, elem := range t {
				walk(elem, depth+1)
			}
		case *rawStream:
			if r.resolve(t.dict["Type"]) == Name("EmbeddedFile") {
				addStream("embedded", t)
			}
			walk(t.dict, depth+1)
		}
	}
	for num := range live {
		obj, err := r.object(num)
		if err != nil || obj == nil {
			continue
		}
		walk(obj, 0)
	}
	return out
}
