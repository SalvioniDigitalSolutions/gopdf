package gopdf

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
)

// textScrubber matches and replaces literal mappings and regular expressions
// across object-graph strings, content-stream inline dictionaries, XFA XML,
// and annotation appearances.
type textScrubber struct {
	subs      []Pseudonym
	patterns  []*regexp.Regexp
	mode      matchMode
	exactSubs bool
}

func (sc textScrubber) empty() bool {
	return len(sc.subs) == 0 && len(sc.patterns) == 0
}

func (sc textScrubber) replace(s string) string {
	if sc.exactSubs {
		for _, sub := range sc.subs {
			if sub.From != "" {
				s = strings.ReplaceAll(s, sub.From, sub.To)
			}
		}
	} else {
		for _, sub := range sc.subs {
			if sub.From == "" {
				continue
			}
			ranges := literalRanges(s, sub.From, sc.mode)
			if len(ranges) == 0 {
				continue
			}
			var b strings.Builder
			at := 0
			for _, rg := range ranges {
				b.WriteString(s[at:rg[0]])
				b.WriteString(sub.To)
				at = rg[1]
			}
			b.WriteString(s[at:])
			s = b.String()
		}
	}
	for _, re := range sc.patterns {
		if re != nil {
			s = re.ReplaceAllString(s, "")
		}
	}
	return s
}

func (sc textScrubber) findMatch(s string) (string, bool) {
	if sc.exactSubs {
		for _, sub := range sc.subs {
			if sub.From != "" && strings.Contains(s, sub.From) {
				return sub.From, true
			}
		}
	} else {
		for _, sub := range sc.subs {
			if sub.From != "" && containsBounded(s, sub.From, sc.mode) {
				return sub.From, true
			}
		}
	}
	for _, re := range sc.patterns {
		if re != nil {
			if m := re.FindString(s); m != "" {
				return m, true
			}
		}
	}
	return "", false
}

func (sc textScrubber) matches(s string) bool {
	_, ok := sc.findMatch(s)
	return ok
}

// scrubObjectStringsWith rewrites every non-binary string in the reachable
// object graph (/Outlines, /StructTreeRoot, AcroForm fields including /V arrays
// and /Opt, /Link /URI actions, annotations, etc.) using sc.
func scrubObjectStringsWith(rw *rewriter, sc textScrubber) error {
	if sc.empty() {
		return nil
	}
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	for num := range live {
		obj, err := rw.object(num)
		if err != nil || obj == nil {
			continue
		}
		if out, changed := substituteStringsWith(rw.r, obj, sc, 0); changed {
			rw.replace[num] = out
		}
	}
	return nil
}

// substituteStringsWith deep-copies v, applying sc to every non-binary PDF
// string and Metadata/XML stream it contains.
func substituteStringsWith(r *Reader, v any, sc textScrubber, depth int) (any, bool) {
	if depth > maxCopyDepth {
		return v, false
	}
	switch t := v.(type) {
	case String:
		text := decodeTextString(t)
		got := sc.replace(text)
		if got == text {
			return t, false
		}
		return String(textStringBytes(got)), true

	case Dict:
		isSig := r_isSignature(t)
		isFontDesc := t["Type"] == Name("FontDescriptor")
		isCIDInfo := t["Registry"] != nil && t["Ordering"] != nil && t["Supplement"] != nil
		var out Dict
		for _, k := range sortedKeys(t) {
			if isSig && (k == "Contents" || k == "ByteRange") {
				continue
			}
			if isFontDesc && k == "Panose" {
				continue
			}
			if isCIDInfo && (k == "Registry" || k == "Ordering") {
				continue
			}
			cp, changed := substituteStringsWith(r, t[k], sc, depth+1)
			if !changed {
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
		if isAnnotation(t) {
			delete(out, "AP")
			out["NeedAppearances"] = true
		}
		return out, true

	case Array:
		isIndexed := len(t) >= 4 && t[0] == Name("Indexed")
		var out Array
		for i, e := range t {
			if isIndexed && i == 3 {
				continue
			}
			cp, changed := substituteStringsWith(r, e, sc, depth+1)
			if !changed {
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
		dict, changed := substituteStringsWith(r, t.dict, sc, depth+1)
		d, _ := dict.(Dict)
		if d == nil {
			d = t.dict
		}
		if t.dict["Subtype"] == Name("XML") || t.dict["Type"] == Name("Metadata") {
			var raw []byte
			var err error
			if r != nil {
				raw, err = r.decodeStream(t.dict, t.data)
			} else if _, filtered := t.dict["Filter"]; !filtered {
				raw = t.data
			} else {
				err = errSyntax
			}
			if err == nil {
				got := sc.replace(string(raw))
				if got != string(raw) {
					if _, filtered := t.dict["Filter"]; filtered {
						return compressedStreamWith(d, []byte(got)), true
					}
					return &rawStream{dict: d, data: []byte(got)}, true
				}
			}
		}
		if changed {
			return &rawStream{dict: d, data: t.data}, true
		}
		return t, false
	}
	return v, false
}

// Strings that live inside content streams as operands.
//
// The page rewrite handles what is drawn; scrubStrings handles the
// strings of the object graph. A marked-content sequence carries a third
// kind: /Span << /ActualText (…) >> BDC puts the text a screen reader
// should speak — or what the glyphs abbreviate — into an inline
// dictionary of the content stream, and /Alt and /E travel the same way.
// A tagged document written by Word or Acrobat holds every word of the
// page there a second time. Neither pass above reaches it, so this one
// walks the content streams and rewrites the strings of every inline
// dictionary it finds.

// scrubContentStrings substitutes inside the inline dictionaries of every
// reachable content stream: page contents, form XObjects (appearance
// streams and stamps included) and tiling patterns.
func scrubContentStrings(rw *rewriter, subs []Pseudonym) error {
	return scrubContentStringsWith(rw, textScrubber{subs: subs, exactSubs: true})
}

func scrubContentStringsWith(rw *rewriter, sc textScrubber) error {
	if sc.empty() {
		return nil
	}
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	// Page content streams, found through the pages AS THEY WILL BE
	// WRITTEN: the redactor merges a page's content into a new object
	// and re-points the page at it, so the original page dictionary
	// would name a stream that no longer ships.
	contents := map[int]bool{}
	for num := range live {
		obj, err := rw.object(num)
		if err != nil {
			continue
		}
		d, ok := obj.(Dict)
		if !ok || d["Type"] != Name("Page") {
			continue
		}
		for _, ref := range contentRefs(rw, d["Contents"]) {
			contents[ref] = true
		}
	}
	for num := range live {
		obj, err := rw.object(num)
		if err != nil || obj == nil {
			continue
		}
		stm, ok := obj.(*rawStream)
		if !ok {
			continue
		}
		pt, _ := toInt(stm.dict["PatternType"])
		if !contents[num] && stm.dict["Subtype"] != Name("Form") && pt != 1 {
			continue
		}
		data, err := rw.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			continue
		}
		toks, truncated := tokenizeContentLimited(data)
		if truncated {
			continue
		}
		var out bytes.Buffer
		cursor := 0
		changed := false
		for _, t := range toks {
			d, ok := t.val.(Dict)
			if !ok {
				continue
			}
			nd, ch := substituteStringsWith(rw.r, d, sc, 0)
			if !ch {
				continue
			}
			out.Write(data[cursor:t.start])
			writeValue(&out, nd, &writeCtx{})
			cursor = t.end
			changed = true
		}
		if !changed {
			continue
		}
		out.Write(data[cursor:])
		rw.replace[num] = compressedStreamWith(stm.dict, out.Bytes())
	}
	return nil
}

// contentRefs lists the object numbers a page's Contents entry names —
// one reference, an array of them, or a reference to such an array —
// following substitutions rather than the source file.
func contentRefs(rw *rewriter, v any) []int {
	var out []int
	switch t := v.(type) {
	case Ref:
		if obj, err := rw.object(t.Num); err == nil {
			if arr, ok := obj.(Array); ok {
				for _, e := range arr {
					if r, ok := e.(Ref); ok {
						out = append(out, r.Num)
					}
				}
				return out
			}
		}
		out = append(out, t.Num)
	case Array:
		for _, e := range t {
			if r, ok := e.(Ref); ok {
				out = append(out, r.Num)
			}
		}
	}
	return out
}

// scrubXFA substitutes inside an XFA form's XML streams. A dynamic form
// keeps every field value in its datasets packet — a stream of XML the
// string pass never reads — under /AcroForm /XFA, either one stream or
// an array of (name, stream) pairs.
func scrubXFA(rw *rewriter, subs []Pseudonym) error {
	return scrubXFAWith(rw, textScrubber{subs: subs, exactSubs: true})
}

func xfaStreamRefs(rw *rewriter) []Ref {
	rootRef, ok := rw.r.trailer["Root"].(Ref)
	if !ok {
		return nil
	}
	resolveObj := func(v any) any {
		if ref, isRef := v.(Ref); isRef {
			if obj, err := rw.object(ref.Num); err == nil {
				return obj
			}
		}
		return rw.r.resolve(v)
	}
	root, _ := resolveObj(rootRef).(Dict)
	acro, _ := resolveObj(root["AcroForm"]).(Dict)
	if acro == nil {
		return nil
	}
	var refs []Ref
	switch x := acro["XFA"].(type) {
	case Ref:
		if arr, ok := resolveObj(x).(Array); ok {
			for _, e := range arr {
				if r, ok := e.(Ref); ok {
					refs = append(refs, r)
				}
			}
		} else {
			refs = append(refs, x)
		}
	case Array:
		for _, e := range x {
			if r, ok := e.(Ref); ok {
				refs = append(refs, r)
			}
		}
	default:
		if arr, ok := resolveObj(acro["XFA"]).(Array); ok {
			for _, e := range arr {
				if r, ok := e.(Ref); ok {
					refs = append(refs, r)
				}
			}
		}
	}
	return refs
}

func scrubXFAWith(rw *rewriter, sc textScrubber) error {
	if sc.empty() {
		return nil
	}
	for _, ref := range xfaStreamRefs(rw) {
		obj, err := rw.object(ref.Num)
		if err != nil {
			continue
		}
		stm, ok := obj.(*rawStream)
		if !ok {
			continue
		}
		data, err := rw.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			continue
		}
		got := sc.replace(string(data))
		if got == string(data) {
			continue
		}
		rw.replace[ref.Num] = compressedStreamWith(stm.dict, []byte(got))
	}
	return nil
}

// stripLeakRoutesInGraph drops, from every reachable page and image, the
// entries that carry a copy of the unredacted content (see
// redact_harden.go): a page's /Thumb and /PieceInfo, an image's
// /Alternates. The redactor does this per page as it works; the
// pseudonymizer rewrites the graph instead, so it does it here.
func stripLeakRoutesInGraph(rw *rewriter) error {
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	for num := range live {
		obj, err := rw.object(num)
		if err != nil || obj == nil {
			continue
		}
		switch t := obj.(type) {
		case Dict:
			if t["Type"] != Name("Page") {
				continue
			}
			d := cloneDict(t)
			if len(stripLeakRoutes(d, leakRoutesOnPage)) > 0 {
				rw.replace[num] = d
			}
		case *rawStream:
			if t.dict["Subtype"] != Name("Image") {
				continue
			}
			d := cloneDict(t.dict)
			if len(stripLeakRoutes(d, leakRoutesOnImage)) > 0 {
				rw.replace[num] = &rawStream{dict: d, data: t.data}
			}
		}
	}
	return nil
}

// dropTaintedAppearances removes the appearance streams of annotations
// that draw a target — a FreeText note, a filled field, a stamp — and
// deletes the target from the annotation's own strings, asking the
// viewer to draw the annotation again from what it now says. The
// pseudonymizer does this for every annotation whose strings it
// rewrites; the redactor cannot rewrite a drawn appearance, so it
// drops the ones that show a literal or pattern match.
func dropTaintedAppearances(rw *rewriter, subs []Pseudonym) error {
	return dropTaintedAppearancesWith(rw, textScrubber{subs: subs, exactSubs: true})
}

func dropTaintedAppearancesWith(rw *rewriter, sc textScrubber) error {
	if sc.empty() {
		return nil
	}
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	for num := range live {
		obj, err := rw.object(num)
		if err != nil {
			continue
		}
		d, ok := obj.(Dict)
		if !ok || !isAnnotation(d) {
			continue
		}
		ap, hasAP := rw.r.resolve(d["AP"]).(Dict)
		tainted := false
		for _, key := range []Name{"Contents", "V", "T", "TU", "RC", "DV", "Subj", "Opt"} {
			if valueMatchesScrubber(rw.r, d[key], sc, 0) {
				tainted = true
				break
			}
		}
		if hasAP && !tainted {
			for _, stm := range appearanceStreamsOf(rw, ap) {
				if appearanceMatchesScrubber(rw.r, stm, sc) {
					tainted = true
					break
				}
			}
		}
		if !tainted {
			continue
		}
		nd := cloneDict(d)
		for _, key := range []Name{"Contents", "V", "T", "TU", "RC", "DV", "Subj", "Opt"} {
			if val, exists := nd[key]; exists {
				if cp, ch := substituteStringsWith(rw.r, val, sc, 0); ch {
					nd[key] = cp
				}
			}
		}
		if hasAP {
			delete(nd, "AP")
			nd["NeedAppearances"] = true
		}
		rw.replace[num] = nd
	}
	return nil
}

func valueMatchesScrubber(r *Reader, v any, sc textScrubber, depth int) bool {
	if depth > maxCopyDepth || v == nil {
		return false
	}
	switch t := r.resolve(v).(type) {
	case String:
		return sc.matches(decodeTextString(t))
	case Array:
		for _, e := range t {
			if valueMatchesScrubber(r, e, sc, depth+1) {
				return true
			}
		}
	case Dict:
		for _, k := range sortedKeys(t) {
			if valueMatchesScrubber(r, t[k], sc, depth+1) {
				return true
			}
		}
	}
	return false
}

// appearanceMatchesScrubber decodes an annotation appearance stream using
// textExtractor (catching CID/Type0 fonts and TJ-kerned arrays) and also
// checks raw string/dict tokens inside the stream.
func appearanceMatchesScrubber(r *Reader, stm *rawStream, sc textScrubber) bool {
	if extracted := extractAppearanceText(r, stm); extracted != "" {
		dehy := dehyphenate(extracted)
		for _, reading := range []string{extracted, dehy, flattenSpace(dehy)} {
			if sc.matches(reading) {
				return true
			}
		}
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return false
	}
	for _, tok := range tokenizeContent(data) {
		switch v := tok.val.(type) {
		case String:
			if sc.matches(string(v)) || sc.matches(decodeTextString(v)) {
				return true
			}
		case Dict:
			if valueMatchesScrubber(r, v, sc, 0) {
				return true
			}
		}
	}
	return false
}

// findObjectGraphResidue verifies that no matched literal or pattern remains
// in reachable object-graph strings (/Outlines, /StructTreeRoot, annotations,
// AcroForm fields, /Link /URI, /Metadata), inline content-stream dictionaries
// (/ActualText, /Alt, /E), or /AcroForm /XFA streams.
func findObjectGraphResidue(r *Reader, sc textScrubber) error {
	if sc.empty() {
		return nil
	}
	rw := newRewriter(r)
	live, err := rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	contents := map[int]bool{}
	for num := range live {
		obj, err := r.object(num)
		if err != nil {
			continue
		}
		if d, ok := obj.(Dict); ok && d["Type"] == Name("Page") {
			for _, ref := range contentRefs(rw, d["Contents"]) {
				contents[ref] = true
			}
		}
	}
	xfaNums := map[int]bool{}
	for _, ref := range xfaStreamRefs(rw) {
		xfaNums[ref.Num] = true
	}

	for num := range live {
		obj, err := r.object(num)
		if err != nil || obj == nil {
			continue
		}
		if what := residueInValueWith(r, obj, sc, 0); what != "" {
			return fmt.Errorf("gopdf: %q survives in object %d after redaction; the output has been withheld", what, num)
		}
		stm, ok := obj.(*rawStream)
		if !ok {
			continue
		}
		if xfaNums[num] {
			if data, err := r.decodeStream(stm.dict, stm.data); err == nil {
				if m, hit := sc.findMatch(string(data)); hit {
					return fmt.Errorf("gopdf: %q survives in XFA stream %d after redaction; the output has been withheld", m, num)
				}
			}
		}
		pt, _ := toInt(stm.dict["PatternType"])
		if stm.dict["Subtype"] == Name("Form") || pt == 1 {
			// A form the pages never draw is not read back by the page
			// text check, yet the file still carries what it shows.
			if extracted := extractAppearanceText(r, stm); extracted != "" {
				dehy := dehyphenate(extracted)
				for _, reading := range []string{extracted, dehy, flattenSpace(dehy)} {
					if m, hit := sc.findMatch(reading); hit {
						return fmt.Errorf("gopdf: %q survives in form XObject %d after redaction; the output has been withheld", m, num)
					}
				}
			}
		}
		if contents[num] || stm.dict["Subtype"] == Name("Form") || pt == 1 {
			data, err := r.decodeStream(stm.dict, stm.data)
			if err != nil {
				continue
			}
			toks, truncated := tokenizeContentLimited(data)
			if truncated {
				continue
			}
			for _, tok := range toks {
				if d, ok := tok.val.(Dict); ok {
					if what := residueInValueWith(r, d, sc, 0); what != "" {
						return fmt.Errorf("gopdf: %q survives in marked-content dictionary of stream %d after redaction; the output has been withheld", what, num)
					}
				}
			}
		}
	}
	return nil
}

func residueInValueWith(r *Reader, v any, sc textScrubber, depth int) string {
	if depth > maxCopyDepth || v == nil {
		return ""
	}
	switch t := v.(type) {
	case String:
		text := decodeTextString(t)
		if m, hit := sc.findMatch(text); hit {
			return m
		}
		if flat := flattenSpace(dehyphenate(text)); flat != text {
			if m, hit := sc.findMatch(flat); hit {
				return m
			}
		}
	case Dict:
		isSig := r_isSignature(t)
		isFontDesc := t["Type"] == Name("FontDescriptor")
		isCIDInfo := t["Registry"] != nil && t["Ordering"] != nil && t["Supplement"] != nil
		for _, k := range sortedKeys(t) {
			if isSig && (k == "Contents" || k == "ByteRange") {
				continue
			}
			if isFontDesc && k == "Panose" {
				continue
			}
			if isCIDInfo && (k == "Registry" || k == "Ordering") {
				continue
			}
			if what := residueInValueWith(r, t[k], sc, depth+1); what != "" {
				return what
			}
		}
	case Array:
		isIndexed := len(t) >= 4 && t[0] == Name("Indexed")
		for i, e := range t {
			if isIndexed && i == 3 {
				continue
			}
			if what := residueInValueWith(r, e, sc, depth+1); what != "" {
				return what
			}
		}
	case *rawStream:
		if what := residueInValueWith(r, t.dict, sc, depth+1); what != "" {
			return what
		}
		if t.dict["Type"] == Name("Metadata") || t.dict["Subtype"] == Name("XML") {
			if data, err := r.decodeStream(t.dict, t.data); err == nil {
				if m, hit := sc.findMatch(string(data)); hit {
					return m
				}
			}
		}
	}
	return ""
}

// appearanceStreamsOf lists the streams an /AP dictionary reaches: the
// normal, rollover and down appearances, each either a stream or a
// dictionary of state-named streams.
func appearanceStreamsOf(rw *rewriter, ap Dict) []*rawStream {
	var out []*rawStream
	for _, key := range []Name{"N", "R", "D"} {
		switch v := rw.r.resolve(ap[key]).(type) {
		case *rawStream:
			out = append(out, v)
		case Dict:
			for _, k := range sortedKeys(v) {
				if stm, ok := rw.r.resolve(v[k]).(*rawStream); ok {
					out = append(out, stm)
				}
			}
		}
	}
	return out
}

// mentionsAny reports whether s contains the From of any mapping.
func mentionsAny(s string, subs []Pseudonym) bool {
	for _, sub := range subs {
		if sub.From != "" && strings.Contains(s, sub.From) {
			return true
		}
	}
	return false
}
