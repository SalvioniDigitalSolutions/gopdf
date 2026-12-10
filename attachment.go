package gopdf

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Embedded files.
//
// A PDF can carry other files inside it: the spreadsheet a table came
// from, the original of a scan, a signed original beside a flattened
// copy. They travel with the document, no page draws them, and nothing
// about looking at the pages reveals they are there.
//
// That makes them a feature and a hazard in the same breath. A library
// that redacts a document and leaves its attachments alone has removed
// the words from the page and left the source document sitting behind
// them, so they are worth being able to see, take out, and put in.
//
// They live in two places. The document's own list is a name tree under
// the catalog, and a file attachment annotation puts one on a page — the
// paperclip a reader clicks. Both are read here.

// RelatedFile is a secondary stream paired with an embedded file through its
// file specification's /RF (related files) dictionary (ISO 32000-1 §7.11.4.2).
type RelatedFile struct {
	Name string

	r      *Reader
	stream *rawStream
}

// Data returns the related file's decoded and decrypted bytes.
func (rf RelatedFile) Data() ([]byte, error) {
	if rf.stream == nil {
		return nil, errors.New("gopdf: related file carries no data")
	}
	return rf.r.decodeStream(rf.stream.dict, rf.stream.data)
}

// RelatedFileInput describes a related file to embed alongside an attachment.
type RelatedFileInput struct {
	Name     string
	MIMEType string
	Data     []byte
}

// AttachmentOptions configures metadata, related files (/RF), and portfolio
// collection item fields (/CI, ISO 32000-1 §12.3.5.3) for an attachment.
type AttachmentOptions struct {
	Description    string
	MIMEType       string
	RelatedFiles   []RelatedFileInput
	CollectionItem map[string]any // values: string, int/int64, float64, or time.Time
}

// Attachment is a file carried inside a document.
type Attachment struct {
	// Name is what the document calls the file.
	Name string
	// Description is the note attached to it, where there is one.
	Description string
	// MIMEType is the /Subtype the file specification declares.
	MIMEType string
	// AFRelationship is the PDF/A-3 /AFRelationship value (e.g. "Data",
	// "Alternative", "Source", "Supplement"), when declared on the file spec.
	AFRelationship string
	// Size is the declared length in bytes, which is not always the
	// actual length: Data is the authority.
	Size int
	// Created and Modified are the file's own dates, where given.
	Created, Modified time.Time
	// Page is the page a file attachment annotation sits on, or -1 for
	// one listed in the document's own collection.
	Page int
	// RelatedFiles lists any files attached through the specification's /RF
	// related-files dictionary (ISO 32000-1 §7.11.4.2).
	RelatedFiles []RelatedFile
	// CollectionItem holds typed metadata fields from the specification's /CI
	// collection item dictionary (ISO 32000-1 §12.3.5.3).
	CollectionItem map[string]any

	r      *Reader
	stream *rawStream
	// ref names the object holding the file specification, which is what
	// removal has to find again.
	ref Ref
}

// Data returns the file's contents, decoded and decrypted.
func (a Attachment) Data() ([]byte, error) {
	if a.stream == nil {
		return nil, errors.New("gopdf: the attachment carries no data")
	}
	return a.r.decodeStream(a.stream.dict, a.stream.data)
}

// Attachments lists every file the document carries.
//
// The document's own collection comes first, in the order the name tree
// gives, followed by the ones attached to pages.
func (r *Reader) Attachments() []Attachment {
	var out []Attachment
	seen := make(map[int]bool)

	addAF := func(raw any, page int) {
		if raw == nil {
			return
		}
		var items Array
		if arr, ok := r.resolve(raw).(Array); ok {
			items = arr
		} else {
			items = Array{raw}
		}
		for _, item := range items {
			if ref, isRef := item.(Ref); isRef && seen[ref.Num] {
				continue
			}
			if a, ok := r.attachment(item, page); ok {
				markSeen(seen, item)
				out = append(out, a)
			}
		}
	}

	cat := r.Catalog()
	if names, ok := r.resolve(cat["Names"]).(Dict); ok {
		for _, e := range r.nameTree(names["EmbeddedFiles"], 0) {
			if ref, isRef := e.value.(Ref); isRef && seen[ref.Num] {
				continue
			}
			if a, ok := r.attachment(e.value, -1); ok {
				if a.Name == "" {
					a.Name = e.key
				}
				markSeen(seen, e.value)
				out = append(out, a)
			}
		}
	}
	addAF(cat["AF"], -1)
	for page := 0; page < len(r.pages); page++ {
		addAF(r.pages[page].dict["AF"], page)
		annots, ok := r.resolve(r.pages[page].dict["Annots"]).(Array)
		if !ok {
			continue
		}
		for _, entry := range annots {
			d, ok := r.resolve(entry).(Dict)
			if !ok || r.resolve(d["Subtype"]) != Name("FileAttachment") {
				continue
			}
			if ref, isRef := d["FS"].(Ref); isRef && seen[ref.Num] {
				continue // already listed in the collection or /AF
			}
			if a, ok := r.attachment(d["FS"], page); ok {
				markSeen(seen, d["FS"])
				out = append(out, a)
			}
		}
	}
	return out
}

func markSeen(seen map[int]bool, v any) {
	if ref, ok := v.(Ref); ok {
		seen[ref.Num] = true
	}
}

// attachment reads one file specification.
func (r *Reader) attachment(v any, page int) (Attachment, bool) {
	return r.attachmentWith(v, page, r.resolve)
}

// attachmentWith reads one file specification, resolving references
// through resolve (an Updater passes one that sees its pending objects).
func (r *Reader) attachmentWith(v any, page int, resolve func(any) any) (Attachment, bool) {
	spec, ok := resolve(v).(Dict)
	if !ok {
		return Attachment{}, false
	}
	ef, ok := resolve(spec["EF"]).(Dict)
	if !ok {
		return Attachment{}, false
	}
	// /F is the file itself; /UF and /DOS and the rest are the same file
	// named for other systems.
	var stm *rawStream
	for _, key := range []Name{"F", "UF", "DOS", "Mac", "Unix"} {
		if s, ok := resolve(ef[key]).(*rawStream); ok {
			stm = s
			break
		}
	}
	if stm == nil {
		return Attachment{}, false
	}
	a := Attachment{r: r, stream: stm, Page: page}
	if ref, ok := v.(Ref); ok {
		a.ref = ref
	}
	for _, key := range []Name{"UF", "F", "Desc"} {
		if s, ok := resolve(spec[key]).(String); ok && key != "Desc" && a.Name == "" {
			a.Name = decodeTextString(s)
		}
	}
	if s, ok := resolve(spec["Desc"]).(String); ok {
		a.Description = decodeTextString(s)
	}
	if rel, ok := resolve(spec["AFRelationship"]).(Name); ok {
		a.AFRelationship = string(rel)
	}
	if s, ok := resolve(stm.dict["Subtype"]).(Name); ok {
		a.MIMEType = unescapeName(string(s))
	}
	if params, ok := resolve(stm.dict["Params"]).(Dict); ok {
		if n, ok := toInt(resolve(params["Size"])); ok {
			a.Size = n
		}
		if s, ok := resolve(params["CreationDate"]).(String); ok {
			a.Created = parsePDFDate(string(s))
		}
		if s, ok := resolve(params["ModDate"]).(String); ok {
			a.Modified = parsePDFDate(string(s))
		}
	}
	if a.Size == 0 {
		if n, ok := toInt(resolve(stm.dict["Length"])); ok {
			a.Size = n
		}
	}
	if rfDict, ok := resolve(spec["RF"]).(Dict); ok {
		for _, key := range []Name{"UF", "F", "DOS", "Mac", "Unix"} {
			arr, ok := resolve(rfDict[key]).(Array)
			if !ok {
				continue
			}
			for i := 0; i+1 < len(arr); i += 2 {
				name, _ := resolve(arr[i]).(String)
				rs, ok := resolve(arr[i+1]).(*rawStream)
				if !ok {
					continue
				}
				a.RelatedFiles = append(a.RelatedFiles, RelatedFile{
					Name:   decodeTextString(name),
					r:      r,
					stream: rs,
				})
			}
			break
		}
	}
	if ciDict, ok := resolve(spec["CI"]).(Dict); ok && len(ciDict) > 0 {
		ci := make(map[string]any)
		for _, k := range sortedKeys(ciDict) {
			if k == "Type" {
				continue
			}
			v := resolve(ciDict[k])
			// Subitem dictionary << /Type /CollectionSubitem /D ... /P ... >>
			if sub, isDict := v.(Dict); isDict {
				if dVal, hasD := sub["D"]; hasD {
					v = resolve(dVal)
				}
			}
			switch tv := v.(type) {
			case String:
				s := decodeTextString(tv)
				if t := parsePDFDate(string(tv)); !t.IsZero() && len(tv) >= 6 && string(tv[:2]) == "D:" {
					ci[string(k)] = t
				} else {
					ci[string(k)] = s
				}
			case int64:
				ci[string(k)] = tv
			case float64:
				ci[string(k)] = tv
			}
		}
		if len(ci) > 0 {
			a.CollectionItem = ci
		}
	}
	return a, true
}

// unescapeName turns a name's #xx escapes back into their characters,
// which a MIME type needs since it contains a slash.
func unescapeName(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && i+2 < len(s) {
			hi, err1 := hexVal(s[i+1])
			lo, err2 := hexVal(s[i+2])
			if err1 == nil && err2 == nil {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

// nameTreeEntry is one name and the value it leads to.
type nameTreeEntry struct {
	key   string
	value any
}

const (
	maxNameTreeDepth   = 32
	maxNameTreeNodes   = 4096
	maxNameTreeEntries = 65536
)

// nameTree flattens a name tree into its entries, in order.
//
// A name tree is a balanced tree of /Kids with the leaves holding /Names
// arrays of alternating keys and values. Reading only the root's /Names
// finds the attachments of a small document and misses every one of a
// large document, which is the kind of difference that shows up late.
func (r *Reader) nameTree(v any, depth int) []nameTreeEntry {
	return r.nameTreeResolve(v, depth, r.resolve)
}

func (r *Reader) nameTreeResolve(v any, depth int, resolve func(any) any) []nameTreeEntry {
	out, _ := r.nameTreeResolveChecked(v, depth, resolve)
	return out
}

// nameTreeWalkState carries the budgets of one name-tree walk. The limits
// are sized to the file: every node and every /Names array is visited at
// most once, so a genuine tree never exceeds them, and complete reports
// whether the walk stopped short.
type nameTreeWalkState struct {
	resolve    func(any) any
	seen       map[Ref]bool
	nodes      int
	maxNodes   int
	maxEntries int
	complete   bool
	out        []nameTreeEntry
}

// nameTreeResolveChecked flattens a name tree and reports whether every
// entry was read; a caller that rewrites the tree must not proceed on a
// partial read, or the entries it missed are dropped from the document.
func (r *Reader) nameTreeResolveChecked(v any, depth int, resolve func(any) any) ([]nameTreeEntry, bool) {
	if r == nil || resolve == nil {
		return nil, true
	}
	st := &nameTreeWalkState{
		resolve:    resolve,
		seen:       make(map[Ref]bool),
		maxNodes:   max(maxNameTreeNodes, len(r.data)/4),
		maxEntries: max(maxNameTreeEntries, len(r.data)/2),
		complete:   true,
	}
	r.nameTreeWalk(v, depth, st)
	return st.out, st.complete
}

func (r *Reader) nameTreeWalk(v any, depth int, st *nameTreeWalkState) {
	if depth > maxNameTreeDepth || st.nodes >= st.maxNodes || len(st.out) >= st.maxEntries {
		st.complete = false
		return
	}
	if ref, ok := v.(Ref); ok {
		if st.seen[ref] {
			return
		}
		st.seen[ref] = true
	}
	st.nodes++
	node, ok := st.resolve(v).(Dict)
	if !ok {
		return
	}
	// A /Names or /Kids array shared by several nodes is read once, so a
	// crafted tree cannot multiply the work of walking it.
	if ref, ok := node["Names"].(Ref); !ok || !st.seen[ref] {
		if ok {
			st.seen[ref] = true
		}
		if arr, ok := st.resolve(node["Names"]).(Array); ok {
			for i := 0; i+1 < len(arr); i += 2 {
				if len(st.out) >= st.maxEntries {
					st.complete = false
					return
				}
				key, _ := st.resolve(arr[i]).(String)
				st.out = append(st.out, nameTreeEntry{key: decodeTextString(key), value: arr[i+1]})
			}
		}
	}
	if ref, ok := node["Kids"].(Ref); ok {
		if st.seen[ref] {
			return
		}
		st.seen[ref] = true
	}
	if kids, ok := st.resolve(node["Kids"]).(Array); ok {
		for _, kid := range kids {
			if st.nodes >= st.maxNodes || len(st.out) >= st.maxEntries {
				st.complete = false
				return
			}
			r.nameTreeWalk(kid, depth+1, st)
		}
	}
}

// nameTree flattens a name tree in the context of pending incremental updates,
// consulting u.changed before falling back to u.r. It fails rather than
// return a partial list, since every caller writes the list back as the
// whole tree.
func (u *Updater) nameTree(v any) ([]nameTreeEntry, error) {
	out, complete := u.r.nameTreeResolveChecked(v, 0, u.resolveForEdit)
	if !complete {
		return nil, errors.New("gopdf: name tree exceeds the limits for reading it; rewriting it would drop entries")
	}
	return out, nil
}

// --- writing ---

// pendingAttachment is a file waiting to be written into a document
// being built.
type pendingAttachment struct {
	name           string
	description    string
	mimeType       string
	afRelationship string
	data           []byte
	relatedFiles   []RelatedFileInput
	collectionItem map[string]any
}

// Attach adds a file to a document being built. The name is what a
// reader will see and offer to save it as.
func (d *Document) Attach(name string, data []byte) error {
	return d.AttachWithDescription(name, "", data)
}

// AttachWithDescription adds a file to a document being built, along
// with the note that goes with it.
func (d *Document) AttachWithDescription(name, description string, data []byte) error {
	return d.AttachWithOptions(name, data, AttachmentOptions{Description: description})
}

// AttachWithOptions adds a file to a document being built with optional
// MIME type, related files (/RF), and collection item metadata (/CI).
func (d *Document) AttachWithOptions(name string, data []byte, opts AttachmentOptions) error {
	if name == "" {
		return errors.New("gopdf: an attachment needs a name")
	}
	pa := pendingAttachment{
		name:        name,
		description: opts.Description,
		mimeType:    opts.MIMEType,
		data:        append([]byte(nil), data...),
	}
	for _, rf := range opts.RelatedFiles {
		if rf.Name != "" {
			pa.relatedFiles = append(pa.relatedFiles, RelatedFileInput{
				Name:     rf.Name,
				MIMEType: rf.MIMEType,
				Data:     append([]byte(nil), rf.Data...),
			})
		}
	}
	if len(opts.CollectionItem) > 0 {
		pa.collectionItem = make(map[string]any, len(opts.CollectionItem))
		for k, v := range opts.CollectionItem {
			pa.collectionItem[k] = v
		}
	}
	d.attachments = append(d.attachments, pa)
	return nil
}

// AttachAssociatedFile embeds a PDF/A-3 associated file (ISO 19005-3 /AF) in
// the document being built, recording its MIME type (/Subtype on the
// /EmbeddedFile stream) and relationship (/AFRelationship on the /Filespec,
// e.g. "Data", "Alternative", "Source", "Supplement", or "Unspecified").
func (d *Document) AttachAssociatedFile(name, description, mimeType, relationship string, data []byte) error {
	if name == "" {
		return errors.New("gopdf: an attachment needs a name")
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	relationship = strings.TrimSpace(relationship)
	if relationship == "" {
		relationship = "Unspecified"
	}
	d.attachments = append(d.attachments, pendingAttachment{
		name:           name,
		description:    description,
		mimeType:       mimeType,
		afRelationship: relationship,
		data:           append([]byte(nil), data...),
	})
	return nil
}

func collectionItemToDict(ci map[string]any) Dict {
	if len(ci) == 0 {
		return nil
	}
	out := Dict{"Type": Name("CollectionItem")}
	keys := make([]string, 0, len(ci))
	for k := range ci {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch v := ci[k].(type) {
		case string:
			out[Name(k)] = String(textStringBytes(v))
		case int:
			out[Name(k)] = int64(v)
		case int64:
			out[Name(k)] = v
		case float64:
			out[Name(k)] = v
		case time.Time:
			out[Name(k)] = String(v.UTC().Format("D:20060102150405+00'00'"))
		}
	}
	return out
}

// buildAttachments turns the pending files into objects and returns the
// name tree that lists them, or nil if there are none.
func (d *Document) buildAttachments() any {
	tree, _ := d.buildAttachmentsWithAF()
	return tree
}

// buildAttachmentsWithAF turns the pending files into objects and returns
// both the EmbeddedFiles name tree and the /AF array of associated file
// specification references (nil when none declare an /AFRelationship).
//
// It runs before object numbers are handed out, since everything it adds
// goes into the same pool the rest of the document's copied objects use.
func (d *Document) buildAttachmentsWithAF() (tree any, af Array) {
	if len(d.attachments) == 0 {
		return nil, nil
	}
	type encodedAttach struct {
		keyBytes []byte
		pa       pendingAttachment
	}
	dedup := make(map[string]int, len(d.attachments))
	items := make([]encodedAttach, 0, len(d.attachments))
	for _, f := range d.attachments {
		kb := textStringBytes(f.name)
		ks := string(kb)
		if idx, exists := dedup[ks]; exists {
			items[idx].pa = f
			continue
		}
		dedup[ks] = len(items)
		items = append(items, encodedAttach{keyBytes: kb, pa: f})
	}
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].keyBytes, items[j].keyBytes) < 0 })

	modTime := d.CreationDate
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	modDateStr := String(strings.Trim(pdfDate(modTime), "()"))

	flat := make(Array, 0, len(items)*2)
	for _, it := range items {
		f := it.pa
		params := Dict{"Size": int64(len(f.data))}
		stmDict := Dict{
			"Type":   Name("EmbeddedFile"),
			"Params": params,
		}
		if f.mimeType != "" {
			// writeName encodes "/" as "#2F" per ISO 32000-1 §7.3.5.
			stmDict["Subtype"] = Name(f.mimeType)
		}
		if f.afRelationship != "" {
			// A PDF/A-3 associated file records when it was last changed.
			params["ModDate"] = modDateStr
		}
		stream := rawRef(len(d.raw))
		d.raw = append(d.raw, &rawStream{
			dict: stmDict,
			data: f.data,
		})
		spec := Dict{
			"Type": Name("Filespec"),
			"F":    String(it.keyBytes),
			"UF":   String(it.keyBytes),
			"EF":   Dict{"F": stream, "UF": stream},
		}
		if f.description != "" {
			spec["Desc"] = String(textStringBytes(f.description))
		}
		if f.afRelationship != "" {
			spec["AFRelationship"] = Name(f.afRelationship)
		}
		if len(f.relatedFiles) > 0 {
			rfArr := make(Array, 0, len(f.relatedFiles)*2)
			for _, rf := range f.relatedFiles {
				rfDict := Dict{
					"Type":   Name("EmbeddedFile"),
					"Params": Dict{"Size": int64(len(rf.Data))},
				}
				if rf.MIMEType != "" {
					rfDict["Subtype"] = Name(rf.MIMEType)
				}
				rfRef := rawRef(len(d.raw))
				d.raw = append(d.raw, &rawStream{dict: rfDict, data: rf.Data})
				rfArr = append(rfArr, String(textStringBytes(rf.Name)), rfRef)
			}
			spec["RF"] = Dict{"F": rfArr, "UF": rfArr}
		}
		if ci := collectionItemToDict(f.collectionItem); ci != nil {
			spec["CI"] = ci
		}
		specRef := rawRef(len(d.raw))
		d.raw = append(d.raw, spec)
		flat = append(flat, String(it.keyBytes), specRef)
		if f.afRelationship != "" {
			af = append(af, specRef)
		}
	}
	treeRef := rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{"Names": flat})
	return treeRef, af
}

// Attach adds a file to an existing document, appended incrementally.
func (u *Updater) Attach(name string, data []byte) error {
	return u.AttachWithDescription(name, "", data)
}

// AttachWithDescription adds a file and its note to an existing document.
func (u *Updater) AttachWithDescription(name, description string, data []byte) error {
	return u.AttachWithOptions(name, data, AttachmentOptions{Description: description})
}

// AttachWithOptions adds a file with optional MIME type, related files (/RF),
// and collection item metadata (/CI) to an existing document incrementally.
func (u *Updater) AttachWithOptions(name string, data []byte, opts AttachmentOptions) error {
	if name == "" {
		return errors.New("gopdf: an attachment needs a name")
	}

	// The collection is a name tree, and its entries are sorted by encoded key bytes.
	entries, err := u.currentAttachmentNames()
	if err != nil {
		return err
	}
	spec := u.buildFilespecOpts(name, data, opts)
	entries = append(entries, nameTreeEntry{key: name, value: spec})
	type encodedEntry struct {
		keyBytes []byte
		value    any
	}
	dedup := make(map[string]int, len(entries))
	sorted := make([]encodedEntry, 0, len(entries))
	for _, e := range entries {
		kb := textStringBytes(e.key)
		ks := string(kb)
		if idx, exists := dedup[ks]; exists {
			sorted[idx].value = e.value
			continue
		}
		dedup[ks] = len(sorted)
		sorted = append(sorted, encodedEntry{keyBytes: kb, value: e.value})
	}
	sort.Slice(sorted, func(i, j int) bool { return bytes.Compare(sorted[i].keyBytes, sorted[j].keyBytes) < 0 })

	flat := make(Array, 0, len(sorted)*2)
	for _, e := range sorted {
		flat = append(flat, String(e.keyBytes), e.value)
	}
	tree := u.AddObject(Dict{"Names": flat})

	return u.SetCatalogEntry("Names", u.namesWith("EmbeddedFiles", tree))
}

// currentAttachmentNames lists the collection as it stands, including
// anything an earlier call in this update already added.
//
// The pending catalog has to be consulted first. A document with no
// attachments has no /Names at all, so reading only what the file says
// finds nothing and the second Attach replaces the first — which is the
// kind of bug that looks like the tree is fine and the writing is
// broken.
func (u *Updater) currentAttachmentNames() ([]nameTreeEntry, error) {
	return u.nameTree(u.attachmentTreeRef())
}

// attachmentTreeRef finds the embedded-file tree, preferring the version
// this update has already written over the one in the file.
func (u *Updater) attachmentTreeRef() any {
	cat := u.r.Catalog()
	if pending, ok := u.changed[refNumOr(u.r.trailer["Root"])].(Dict); ok {
		cat = pending
	}
	names, ok := u.r.resolve(u.pendingValue(cat["Names"])).(Dict)
	if !ok {
		return nil
	}
	return names["EmbeddedFiles"]
}

// pendingValue follows a reference to the value this update gave it, if
// it gave it one.
func (u *Updater) pendingValue(v any) any {
	ref, ok := v.(Ref)
	if !ok {
		return v
	}
	if pending, changed := u.changed[ref.Num]; changed {
		return pending
	}
	return v
}

// buildFilespecOpts writes the stream, optional related files (/RF), optional
// collection item (/CI), and the file specification dictionary.
func (u *Updater) buildFilespecOpts(name string, data []byte, opts AttachmentOptions) Ref {
	params := Dict{"Size": int64(len(data))}
	stmDict := Dict{"Type": Name("EmbeddedFile"), "Params": params}
	if opts.MIMEType != "" {
		stmDict["Subtype"] = Name(opts.MIMEType)
	}
	stream := u.AddObject(NewStream(stmDict, data))
	spec := Dict{
		"Type": Name("Filespec"),
		"F":    String(textStringBytes(name)),
		"UF":   String(textStringBytes(name)),
		"EF":   Dict{"F": stream, "UF": stream},
	}
	if opts.Description != "" {
		spec["Desc"] = String(textStringBytes(opts.Description))
	}
	if len(opts.RelatedFiles) > 0 {
		rfArr := make(Array, 0, len(opts.RelatedFiles)*2)
		for _, rf := range opts.RelatedFiles {
			if rf.Name == "" {
				continue
			}
			rfDict := Dict{
				"Type":   Name("EmbeddedFile"),
				"Params": Dict{"Size": int64(len(rf.Data))},
			}
			if rf.MIMEType != "" {
				rfDict["Subtype"] = Name(rf.MIMEType)
			}
			rfRef := u.AddObject(NewStream(rfDict, rf.Data))
			rfArr = append(rfArr, String(textStringBytes(rf.Name)), rfRef)
		}
		if len(rfArr) > 0 {
			spec["RF"] = Dict{"F": rfArr, "UF": rfArr}
		}
	}
	if ci := collectionItemToDict(opts.CollectionItem); ci != nil {
		spec["CI"] = ci
	}
	return u.AddObject(spec)
}

// pendingAttachmentInfo reads one file specification, consulting pending
// objects created in this Updater as well as the underlying Reader.
func (u *Updater) pendingAttachmentInfo(v any, page int) (Attachment, bool) {
	a, ok := u.r.attachmentWith(v, page, u.resolveForEdit)
	if ok && a.Size == 0 && a.stream != nil {
		// A stream this update created has no /Length until it is written.
		a.Size = len(a.stream.data)
	}
	return a, ok
}

// workingCatalog returns the catalog dictionary including any pending edits
// made in this Updater.
func (u *Updater) workingCatalog() Dict {
	cat := u.r.Catalog()
	if pending, ok := u.changed[refNumOr(u.r.trailer["Root"])].(Dict); ok {
		return pending
	}
	return cat
}

// RemoveAttachments takes files out of a document.
//
// It returns how many it removed. The file specifications and their underlying
// embedded file streams are emptied rather than merely unlinked from the
// collection, because an object a document no longer points at is still an
// object in the file: an incremental update appends, and what it stops
// referring to is still there to be found.
func (u *Updater) RemoveAttachments(drop func(Attachment) bool) (int, error) {
	treeEntries, err := u.currentAttachmentNames()
	if err != nil {
		return 0, err
	}
	cat := u.workingCatalog()
	hasAF := cat != nil && cat["AF"] != nil
	if !hasAF {
		for page := 0; page < len(u.r.pages); page++ {
			pageNum, _ := u.r.pageObjectNumber(page)
			pd := u.pageDict(pageNum, page)
			if pd != nil && pd["AF"] != nil {
				hasAF = true
				break
			}
		}
	}
	if len(u.r.Attachments()) == 0 && len(treeEntries) == 0 && !hasAF {
		return 0, nil
	}

	removed := 0
	kept := make([]nameTreeEntry, 0, len(treeEntries))
	droppedSpecs := make(map[int]bool)
	droppedStreams := make(map[int]bool)

	recordDrop := func(v any) {
		if ref, ok := v.(Ref); ok && ref.Num > 0 {
			droppedSpecs[ref.Num] = true
		}
		spec, ok := u.resolveForEdit(v).(Dict)
		if !ok {
			return
		}
		if ef, ok := u.resolveForEdit(spec["EF"]).(Dict); ok {
			for _, k := range sortedKeys(ef) {
				if sRef, ok := ef[k].(Ref); ok && sRef.Num > 0 {
					droppedStreams[sRef.Num] = true
				}
			}
		}
		// Related files (/RF) travel with the file and go with it.
		if rf, ok := u.resolveForEdit(spec["RF"]).(Dict); ok {
			for _, k := range sortedKeys(rf) {
				arr, _ := u.resolveForEdit(rf[k]).(Array)
				for i := 1; i < len(arr); i += 2 {
					if sRef, ok := arr[i].(Ref); ok && sRef.Num > 0 {
						droppedStreams[sRef.Num] = true
					}
				}
			}
		}
	}

	treeChanged := false
	for _, e := range treeEntries {
		a, ok := u.pendingAttachmentInfo(e.value, -1)
		if !ok {
			kept = append(kept, e)
			continue
		}
		if a.Name == "" {
			a.Name = e.key
		}
		if drop != nil && !drop(a) {
			kept = append(kept, e)
			continue
		}
		if ref, isRef := e.value.(Ref); !isRef || !droppedSpecs[ref.Num] {
			removed++
		}
		treeChanged = true
		recordDrop(e.value)
	}

	filterAF := func(raw any, page int) (Array, bool) {
		if raw == nil {
			return nil, false
		}
		var items Array
		if arr, ok := u.resolveForEdit(raw).(Array); ok {
			items = arr
		} else {
			items = Array{raw}
		}
		var keep Array
		changed := false
		for _, item := range items {
			if ref, isRef := item.(Ref); isRef && droppedSpecs[ref.Num] {
				changed = true
				continue
			}
			a, ok := u.pendingAttachmentInfo(item, page)
			if !ok {
				keep = append(keep, item)
				continue
			}
			if drop != nil && !drop(a) {
				keep = append(keep, item)
				continue
			}
			removed++
			changed = true
			recordDrop(item)
		}
		return keep, changed
	}

	if cat != nil {
		if keepAF, changed := filterAF(cat["AF"], -1); changed {
			var nextVal any
			if len(keepAF) > 0 {
				nextVal = keepAF
			}
			if err := u.SetCatalogEntry("AF", nextVal); err != nil {
				return removed, err
			}
		}
	}

	// Page-level /AF arrays and file attachment annotations.
	for page := 0; page < len(u.r.pages); page++ {
		pageNum, _ := u.r.pageObjectNumber(page)
		pd := u.pageDict(pageNum, page)
		if pd == nil {
			continue
		}
		if keepAF, changed := filterAF(pd["AF"], page); changed {
			var nextVal any
			if len(keepAF) > 0 {
				nextVal = keepAF
			}
			if err := u.SetPageEntry(page, "AF", nextVal); err != nil {
				return removed, err
			}
		}
		annots, ok := u.resolveForEdit(pd["Annots"]).(Array)
		if !ok {
			continue
		}
		var keep Array
		changed := false
		for _, entry := range annots {
			d, ok := u.resolveForEdit(entry).(Dict)
			if !ok || u.resolveForEdit(d["Subtype"]) != Name("FileAttachment") {
				keep = append(keep, entry)
				continue
			}
			alreadyDropped := false
			if ref, isRef := d["FS"].(Ref); isRef && droppedSpecs[ref.Num] {
				alreadyDropped = true
			}
			if !alreadyDropped {
				a, ok := u.pendingAttachmentInfo(d["FS"], page)
				if !ok || (drop != nil && !drop(a)) {
					keep = append(keep, entry)
					continue
				}
				removed++
			}
			changed = true
			recordDrop(d["FS"])
		}
		if changed {
			if err := u.SetPageEntry(page, "Annots", keep); err != nil {
				return removed, err
			}
		}
	}
	if removed == 0 {
		return 0, nil
	}

	// Emptying the specifications and underlying embedded file streams clears
	// their live references in the latest revision.
	for num := range droppedStreams {
		if err := u.SetObject(Ref{Num: num}, NewStream(Dict{"Type": Name("EmbeddedFile")}, nil)); err != nil {
			return removed, fmt.Errorf("gopdf: removing embedded stream %d: %w", num, err)
		}
	}
	for num := range droppedSpecs {
		if err := u.SetObject(Ref{Num: num}, Dict{"Type": Name("Filespec")}); err != nil {
			return removed, fmt.Errorf("gopdf: removing attachment %d: %w", num, err)
		}
	}
	if treeChanged {
		// The collection is a name tree, sorted by encoded key bytes.
		type encodedKept struct {
			keyBytes []byte
			value    any
		}
		sortedKept := make([]encodedKept, 0, len(kept))
		for _, e := range kept {
			sortedKept = append(sortedKept, encodedKept{keyBytes: textStringBytes(e.key), value: e.value})
		}
		sort.Slice(sortedKept, func(i, j int) bool { return bytes.Compare(sortedKept[i].keyBytes, sortedKept[j].keyBytes) < 0 })
		flat := make(Array, 0, len(sortedKept)*2)
		for _, e := range sortedKept {
			flat = append(flat, String(e.keyBytes), e.value)
		}
		var tree any
		if len(flat) > 0 {
			tree = u.AddObject(Dict{"Names": flat})
		}
		names := u.namesWith("EmbeddedFiles", tree)
		if len(names) == 0 {
			return removed, u.SetCatalogEntry("Names", nil)
		}
		return removed, u.SetCatalogEntry("Names", names)
	}
	return removed, nil
}

// namesWith returns the catalog's /Names dictionary with one entry set,
// or removed when the value is nil, built on whatever this update has
// already written there.
func (u *Updater) namesWith(key Name, v any) Dict {
	cat := u.r.Catalog()
	if pending, ok := u.changed[refNumOr(u.r.trailer["Root"])].(Dict); ok {
		cat = pending
	}
	names := Dict{}
	if existing, ok := u.r.resolve(u.pendingValue(cat["Names"])).(Dict); ok {
		names = existing.Clone()
	}
	if v == nil {
		delete(names, key)
	} else {
		names[key] = v
	}
	return names
}

// refNumOr is the object number a value references, or zero.
func refNumOr(v any) int {
	if ref, ok := v.(Ref); ok {
		return ref.Num
	}
	return 0
}
