package gopdf

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"sync"
)

// PDF/A: writing a document meant to be readable in fifty years.
//
// The archival profile is mostly a set of refusals. A conforming file may
// not rely on anything outside itself — every font embedded, no
// encryption, no external actions — and must say what its colours mean
// and what it claims to be. None of that changes how a page looks; all of
// it changes whether an archive will accept the file.
//
// Two things are offered. A document being built can be asked for the
// profile, which adds what it requires and refuses what it forbids. And
// an existing document can be checked against it, which is the more
// useful of the two: a caller is far likelier to have a file and a
// question than a blank page and an intention.

// PDFAConformance names a level of the archival profile.
type PDFAConformance string

const (
	// PDFA2b is the level that asks the file to be self-contained and to
	// look the same everywhere. It is what most archives require.
	PDFA2b PDFAConformance = "2B"
	// PDFA2u adds that every glyph must map to a character, so the text
	// can be extracted and searched.
	PDFA2u PDFAConformance = "2U"
	// PDFA2a extends PDF/A-2u with Level A structural accessibility
	// (/MarkInfo /Marked true, /StructTreeRoot, and /Lang).
	PDFA2a PDFAConformance = "2A"
	// PDFA3b extends PDF/A-2b to allow arbitrary associated files (/AF)
	// to be embedded inside the archival document.
	PDFA3b PDFAConformance = "3B"
	// PDFA3u extends PDF/A-2u to allow arbitrary associated files (/AF)
	// while requiring every glyph to map to a Unicode character.
	PDFA3u PDFAConformance = "3U"
	// PDFA3a extends PDF/A-3u with Level A structural accessibility
	// (/MarkInfo /Marked true, /StructTreeRoot, and /Lang).
	PDFA3a PDFAConformance = "3A"
)

// SetPDFA asks for a document to be written to the archival profile.
//
// It adds the metadata packet, the colour space declaration and the
// identification the profile requires, and refuses what it forbids:
// encryption is the one this package can otherwise do and PDF/A cannot
// have. Save reports an error rather than writing a file that claims a
// conformance it does not meet.
func (d *Document) SetPDFA(level PDFAConformance) {
	d.pdfa = level
	if level != "" {
		// The profile requires a metadata packet, so asking for one
		// implicitly is kinder than failing at save time for the lack.
		d.wantXMP = true
	}
}

// pdfaCheck reports what stops a document being written to its profile.
func (d *Document) pdfaCheck() error {
	if d.pdfa == "" {
		return nil
	}
	if d.encryptSetup != nil {
		return fmt.Errorf("gopdf: a PDF/A-%s document cannot be encrypted",
			d.pdfa)
	}
	// Every font must travel with the file. The standard fourteen do not,
	// which is the usual reason a document fails the profile.
	for _, f := range d.fonts {
		if f == nil || f.ttf == nil {
			name := "a standard font"
			if f != nil {
				name = f.Name()
			}
			return fmt.Errorf("gopdf: a PDF/A-%s document must embed every font, "+
				"and %s is not embedded — load a font file with LoadFont instead "+
				"of using one of the standard fourteen", d.pdfa, name)
		}
	}
	// Also verify fonts on imported/edited pages (p.ownResources) and imported
	// Form XObjects (d.xobjects), descending recursively into nested forms.
	seenRaw := make(map[int]bool)
	seenStreams := make(map[*rawStream]bool)
	for _, p := range d.pages {
		if p != nil && p.ownResources != nil {
			if err := d.checkRawResourcesFontsEmbedded(p.ownResources, seenRaw, seenStreams, 0); err != nil {
				return err
			}
		}
	}
	for _, xo := range d.xobjects {
		if xo != nil && xo.resources != nil {
			if err := d.checkRawResourcesFontsEmbedded(xo.resources, seenRaw, seenStreams, 0); err != nil {
				return err
			}
		}
	}

	part, _, _, _ := pdfaExtendedPartConfRev(d.pdfa)
	if part == "1" {
		for _, a := range d.alphas {
			if a.fill < 0.999999 || a.stroke < 0.999999 {
				return fmt.Errorf("gopdf: a PDF/A-%s document cannot use transparency (opacity < 1)", d.pdfa)
			}
		}
		for _, img := range d.images {
			if img != nil && img.hasSoftMask() {
				return fmt.Errorf("gopdf: a PDF/A-%s document cannot embed images with soft masks", d.pdfa)
			}
		}
		if len(d.attachments) > 0 {
			return fmt.Errorf("gopdf: a PDF/A-%s document cannot contain embedded file attachments", d.pdfa)
		}
	}
	return nil
}

func (d *Document) resolveRaw(v any) any {
	for depth := 0; depth < 32; depth++ {
		rr, ok := v.(rawRef)
		if !ok {
			return v
		}
		idx := int(rr)
		if idx < 0 || idx >= len(d.raw) {
			return nil
		}
		v = d.raw[idx]
	}
	return nil
}

func (d *Document) rawFontIsEmbedded(dict Dict) bool {
	target := dict
	if d.resolveRaw(dict["Subtype"]) == Name("Type0") {
		desc, ok := d.resolveRaw(dict["DescendantFonts"]).(Array)
		if !ok || len(desc) == 0 {
			return false
		}
		if sub, ok := d.resolveRaw(desc[0]).(Dict); ok {
			target = sub
		}
	}
	if d.resolveRaw(target["Subtype"]) == Name("Type3") {
		return true
	}
	fd, ok := d.resolveRaw(target["FontDescriptor"]).(Dict)
	if !ok {
		return false
	}
	for _, key := range []Name{"FontFile", "FontFile2", "FontFile3"} {
		if _, ok := d.resolveRaw(fd[key]).(*rawStream); ok {
			return true
		}
	}
	return false
}

func (d *Document) checkRawResourcesFontsEmbedded(resObj any, seenRaw map[int]bool, seenStreams map[*rawStream]bool, depth int) error {
	if depth > 16 || resObj == nil {
		return nil
	}
	res, ok := d.resolveRaw(resObj).(Dict)
	if !ok {
		return nil
	}
	if fonts, ok := d.resolveRaw(res["Font"]).(Dict); ok {
		for _, name := range sortedKeys(fonts) {
			entry := fonts[name]
			if rr, isRef := entry.(rawRef); isRef {
				if seenRaw[int(rr)] {
					continue
				}
				seenRaw[int(rr)] = true
			}
			fd, ok := d.resolveRaw(entry).(Dict)
			if !ok {
				continue
			}
			if !d.rawFontIsEmbedded(fd) {
				base := string(name)
				if bf, ok := d.resolveRaw(fd["BaseFont"]).(Name); ok && bf != "" {
					base = string(bf)
				}
				return fmt.Errorf("gopdf: a PDF/A-%s document must embed every font, "+
					"and imported font /%s (%s) is not embedded", d.pdfa, name, base)
			}
		}
	}
	if xobjs, ok := d.resolveRaw(res["XObject"]).(Dict); ok {
		for _, xk := range sortedKeys(xobjs) {
			entry := xobjs[xk]
			if rr, isRef := entry.(rawRef); isRef {
				if seenRaw[int(rr)] {
					continue
				}
				seenRaw[int(rr)] = true
			}
			stm, ok := d.resolveRaw(entry).(*rawStream)
			if !ok || stm == nil || seenStreams[stm] {
				continue
			}
			if d.resolveRaw(stm.dict["Subtype"]) != Name("Form") {
				continue
			}
			seenStreams[stm] = true
			if stm.dict["Resources"] != nil {
				if err := d.checkRawResourcesFontsEmbedded(stm.dict["Resources"], seenRaw, seenStreams, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// buildPDFAExtras returns the sRGB GTS_PDFA1 OutputIntent (with an embedded
// ICC v2.1.0 sRGB IEC61966-2.1 /DestOutputProfile stream) required by strict
// PDF/A validators (including veraPDF and Acrobat Preflight), or nil when no
// profile was requested.
func (d *Document) buildPDFAExtras() any {
	if d.pdfa == "" {
		return nil
	}
	iccRaw := buildSRGBICCProfile()
	iccDict := Dict{
		"N":         3,
		"Alternate": Name("DeviceRGB"),
	}
	iccData := iccRaw
	if d.Compress {
		var zbuf bytes.Buffer
		if zw, err := zlib.NewWriterLevel(&zbuf, zlib.BestCompression); err == nil {
			_, _ = zw.Write(iccRaw)
			if zw.Close() == nil && zbuf.Len() < len(iccRaw) {
				iccData = zbuf.Bytes()
				iccDict["Filter"] = Name("FlateDecode")
			}
		}
	}
	profileRef := rawRef(len(d.raw))
	d.raw = append(d.raw, &rawStream{
		dict: iccDict,
		data: iccData,
	})

	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{
		"Type":                      Name("OutputIntent"),
		"S":                         Name("GTS_PDFA1"),
		"OutputConditionIdentifier": String(textStringBytes("sRGB IEC61966-2.1")),
		"RegistryName":              String(textStringBytes("http://www.color.org")),
		"Info":                      String(textStringBytes("sRGB IEC61966-2.1")),
		"DestOutputProfile":         profileRef,
	})
	return ref
}

var (
	srgbICCOnce  sync.Once
	srgbICCBytes []byte
)

// buildSRGBICCProfile synthesizes a minimal, spec-compliant ICC v2.1.0 sRGB
// IEC61966-2.1 RGB display profile (Bradford-adapted D50 matrix + exact
// IEC 61966-2-1 256-entry 16-bit TRC curve) in pure Go stdlib.
func buildSRGBICCProfile() []byte {
	srgbICCOnce.Do(func() {
		srgbICCBytes = generateSRGBICCProfile()
	})
	out := make([]byte, len(srgbICCBytes))
	copy(out, srgbICCBytes)
	return out
}

func generateSRGBICCProfile() []byte {
	s15Fixed16 := func(v float64) uint32 {
		return uint32(int32(math.Round(v * 65536.0)))
	}
	makeXYZTag := func(x, y, z float64) []byte {
		b := make([]byte, 20)
		copy(b[0:4], "XYZ ")
		binary.BigEndian.PutUint32(b[8:12], s15Fixed16(x))
		binary.BigEndian.PutUint32(b[12:16], s15Fixed16(y))
		binary.BigEndian.PutUint32(b[16:20], s15Fixed16(z))
		return b
	}
	makeDescTag := func(ascii string) []byte {
		ascBytes := append([]byte(ascii), 0)
		// ICC v2 'desc' type: sig(4) + res(4) + asciiLen(4) + ascii + ucLang(4) + ucCount(4) + scriptCode(2) + macCount(1) + macBuf(67)
		b := make([]byte, 12+len(ascBytes)+4+4+2+1+67)
		copy(b[0:4], "desc")
		binary.BigEndian.PutUint32(b[8:12], uint32(len(ascBytes)))
		copy(b[12:12+len(ascBytes)], ascBytes)
		return b
	}
	makeTextTag := func(s string) []byte {
		raw := append([]byte(s), 0)
		b := make([]byte, 8+len(raw))
		copy(b[0:4], "text")
		copy(b[8:], raw)
		return b
	}
	makeSRGBCurveTag := func() []byte {
		const nEntries = 256
		b := make([]byte, 12+nEntries*2)
		copy(b[0:4], "curv")
		binary.BigEndian.PutUint32(b[8:12], nEntries)
		for i := 0; i < nEntries; i++ {
			u := float64(i) / float64(nEntries-1)
			var lin float64
			if u <= 0.04045 {
				lin = u / 12.92
			} else {
				lin = math.Pow((u+0.055)/1.055, 2.4)
			}
			v := int(math.Round(lin * 65535.0))
			if v < 0 {
				v = 0
			} else if v > 65535 {
				v = 65535
			}
			binary.BigEndian.PutUint16(b[12+i*2:14+i*2], uint16(v))
		}
		return b
	}

	type iccTag struct {
		sig    string
		data   []byte
		shared string // reuse offset+size of earlier tag when non-empty
	}
	trc := makeSRGBCurveTag()
	tags := []iccTag{
		{sig: "desc", data: makeDescTag("sRGB IEC61966-2.1")},
		{sig: "cprt", data: makeTextTag("Public Domain")},
		{sig: "wtpt", data: makeXYZTag(0.96420288, 1.0, 0.82490540)},
		{sig: "bkpt", data: makeXYZTag(0.0, 0.0, 0.0)},
		{sig: "rXYZ", data: makeXYZTag(0.43606567, 0.22248840, 0.01391602)},
		{sig: "gXYZ", data: makeXYZTag(0.38514709, 0.71687317, 0.09707642)},
		{sig: "bXYZ", data: makeXYZTag(0.14306641, 0.06060791, 0.71409607)},
		{sig: "rTRC", data: trc},
		{sig: "gTRC", shared: "rTRC"},
		{sig: "bTRC", shared: "rTRC"},
	}

	headerSize := 128
	tableSize := 4 + len(tags)*12
	dataStart := headerSize + tableSize
	// Align tag payloads to 4-byte boundaries per ICC.1.
	type placed struct {
		off, size uint32
	}
	placements := make(map[string]placed, len(tags))
	var payload bytes.Buffer
	for _, tg := range tags {
		if tg.shared != "" {
			placements[tg.sig] = placements[tg.shared]
			continue
		}
		for payload.Len()%4 != 0 {
			payload.WriteByte(0)
		}
		off := uint32(dataStart + payload.Len())
		payload.Write(tg.data)
		placements[tg.sig] = placed{off: off, size: uint32(len(tg.data))}
	}
	for payload.Len()%4 != 0 {
		payload.WriteByte(0)
	}
	totalSize := dataStart + payload.Len()

	out := make([]byte, totalSize)
	binary.BigEndian.PutUint32(out[0:4], uint32(totalSize))
	copy(out[4:8], "none")
	binary.BigEndian.PutUint32(out[8:12], 0x02100000) // ICC v2.1.0
	copy(out[12:16], "mntr")                          // display device class
	copy(out[16:20], "RGB ")                          // colour space
	copy(out[20:24], "XYZ ")                          // PCS
	// Creation date: 2024-01-01 00:00:00 UTC
	binary.BigEndian.PutUint16(out[24:26], 2024)
	binary.BigEndian.PutUint16(out[26:28], 1)
	binary.BigEndian.PutUint16(out[28:30], 1)
	copy(out[36:40], "acsp") // mandatory ICC signature
	// PCS illuminant D50 (0.9642, 1.0000, 0.8249) at bytes 68..79.
	binary.BigEndian.PutUint32(out[68:72], s15Fixed16(0.96420288))
	binary.BigEndian.PutUint32(out[72:76], s15Fixed16(1.0))
	binary.BigEndian.PutUint32(out[76:80], s15Fixed16(0.82490540))
	copy(out[80:84], "gpdf")

	binary.BigEndian.PutUint32(out[headerSize:headerSize+4], uint32(len(tags)))
	for i, tg := range tags {
		pos := headerSize + 4 + i*12
		p := placements[tg.sig]
		copy(out[pos:pos+4], tg.sig)
		binary.BigEndian.PutUint32(out[pos+4:pos+8], p.off)
		binary.BigEndian.PutUint32(out[pos+8:pos+12], p.size)
	}
	copy(out[dataStart:], payload.Bytes())
	return out
}

// checkOutputIntentsProfile verifies that the catalog's /OutputIntents array
// contains at least one OutputIntent dictionary carrying a valid embedded ICC
// /DestOutputProfile stream (required by ISO 19005 / veraPDF).
func checkOutputIntentsProfile(r *Reader, add func(page int, rule, detail string)) {
	intents, ok := r.resolve(r.Catalog()["OutputIntents"]).(Array)
	if !ok || len(intents) == 0 {
		add(-1, "the file must declare an output intent", "the catalog has none")
		return
	}
	hasPDFA1Intent := false
	hasValidProfile := false
	for _, it := range intents {
		d, ok := r.resolve(it).(Dict)
		if !ok {
			continue
		}
		if s, ok := r.resolve(d["S"]).(Name); !ok || s != Name("GTS_PDFA1") {
			continue
		}
		hasPDFA1Intent = true
		profRef, exists := d["DestOutputProfile"]
		if !exists {
			continue
		}
		stm, ok := r.resolve(profRef).(*rawStream)
		if !ok {
			continue
		}
		decoded, err := r.decodeStream(stm.dict, stm.data)
		if err != nil || len(decoded) < 128 || string(decoded[36:40]) != "acsp" {
			add(-1, "the output intent profile must be a valid ICC stream", "invalid /DestOutputProfile ICC header")
			return
		}
		hasValidProfile = true
		break
	}
	if !hasPDFA1Intent {
		add(-1, "the output intent must declare /S /GTS_PDFA1", "no OutputIntent has /S /GTS_PDFA1")
		return
	}
	if !hasValidProfile {
		add(-1, "the output intent must embed a /DestOutputProfile ICC profile", "no GTS_PDFA1 OutputIntent carries a valid /DestOutputProfile stream")
	}
}

// pdfaPartConformance splits a conformance constant such as "2B", "2U", "3B",
// or "3U" into its part number ("2"/"3") and uppercase conformance letter.
func pdfaPartConformance(level PDFAConformance) (part, conf string) {
	s := strings.TrimSpace(string(level))
	if s == "" {
		return "", ""
	}
	if len(s) >= 2 {
		return string(s[0]), strings.ToUpper(string(s[1]))
	}
	return string(s[0]), "B"
}

// pdfaXMP is the part of the metadata packet that identifies the
// conformance level, which is where a reader looks to learn what the file
// claims to be.
func pdfaXMP(level PDFAConformance) string {
	if level == "" {
		return ""
	}
	part, conf, _, _ := pdfaExtendedPartConfRev(level)
	if part == "1" || part == "4" {
		return pdfaExtendedXMP(level)
	}
	if part == "" {
		part, conf = "2", "B"
	} else if conf == "" {
		conf = "B"
	}
	return fmt.Sprintf(
		"   <pdfaid:part xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">%s"+
			"</pdfaid:part>\n"+
			"   <pdfaid:conformance xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">%s"+
			"</pdfaid:conformance>\n", part, conf)
}

// xmpElementOrAttr reads an XMP property written either as an element (with or
// without inline xmlns/other attributes) or as an RDF attribute.
func xmpElementOrAttr(text, name string) string {
	openPrefix := "<" + name
	closeTag := "</" + name + ">"
	search := text
	for {
		idx := strings.Index(search, openPrefix)
		if idx < 0 {
			break
		}
		rest := search[idx+len(openPrefix):]
		if len(rest) == 0 {
			break
		}
		ch := rest[0]
		if ch != '>' && ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			search = rest
			continue
		}
		gt := strings.IndexByte(rest, '>')
		if gt < 0 {
			break
		}
		after := rest[gt+1:]
		end := strings.Index(after, closeTag)
		if end < 0 {
			// Every later candidate lies inside after, so no closing tag
			// can follow one either; rescanning would be quadratic.
			break
		}
		return unescapeXML(strings.TrimSpace(after[:end]))
	}
	return strings.TrimSpace(xmpValue(text, name))
}

// --- checking an existing document ---

// PDFAIssue is one reason a document does not meet the profile.
type PDFAIssue struct {
	// Rule names the requirement, briefly.
	Rule string
	// Detail says what in this document breaks it.
	Detail string
	// Page is where the trouble is, or -1 for the document as a whole.
	Page int
}

func (i PDFAIssue) String() string {
	if i.Page >= 0 {
		return fmt.Sprintf("page %d: %s (%s)", i.Page+1, i.Rule, i.Detail)
	}
	return fmt.Sprintf("%s (%s)", i.Rule, i.Detail)
}

// CheckPDFA reports what stops a document meeting the archival profile.
//
// An empty result means nothing this package can see is wrong, which is
// not the same as a certificate: the profile has requirements about
// colour management and about the internals of embedded font programs
// that a full validator checks and this does not. What it does catch is
// the things that actually go wrong — a font that is not embedded, an
// encrypted file, a reference to something outside the document.
func (r *Reader) CheckPDFA(level PDFAConformance) []PDFAIssue {
	wantPart, wantConf, _, _ := pdfaExtendedPartConfRev(level)
	if wantPart == "1" || wantPart == "4" {
		return checkPDFAExtended(r, level)
	}
	var out []PDFAIssue
	add := func(page int, rule, detail string) {
		out = append(out, PDFAIssue{Rule: rule, Detail: detail, Page: page})
	}

	requireToUnicode := wantConf == "U" || wantConf == "A"
	requireAccessible := wantConf == "A"

	if r.IsEncrypted() {
		add(-1, "the file must not be encrypted", "it is")
	}
	// The identification lives in the metadata packet, and a file
	// claiming nothing is not claiming this.
	x := r.XMP()
	if len(x.Raw) == 0 {
		add(-1, "the file must carry an XMP metadata packet", "there is none")
	} else if !strings.Contains(string(x.Raw), "pdfaid") {
		add(-1, "the metadata must identify the conformance level",
			"the packet has no pdfaid part")
	} else if wantPart != "" {
		xStr := string(x.Raw)
		gotPart := xmpElementOrAttr(xStr, "pdfaid:part")
		if gotPart != wantPart {
			add(-1, "the metadata must identify the requested PDF/A part",
				fmt.Sprintf("pdfaid:part is %q, want %q", gotPart, wantPart))
		}
		if wantConf != "" {
			gotConf := strings.ToUpper(xmpElementOrAttr(xStr, "pdfaid:conformance"))
			if gotConf != wantConf {
				add(-1, "the metadata must identify the requested PDF/A conformance",
					fmt.Sprintf("pdfaid:conformance is %q, want %q", gotConf, wantConf))
			}
		}
	}
	checkOutputIntentsProfile(r, add)
	if requireAccessible {
		// PDF/A Level A (2A / 3A) requires Tagged PDF logical structure and natural language.
		cat := r.Catalog()
		mi, ok := r.resolve(cat["MarkInfo"]).(Dict)
		if !ok || r.resolve(mi["Marked"]) != true {
			add(-1, "PDF/A Level A requires /MarkInfo << /Marked true >>", "missing or false /MarkInfo /Marked")
		}
		if _, ok := r.resolve(cat["StructTreeRoot"]).(Dict); !ok {
			add(-1, "PDF/A Level A requires a Tagged PDF /StructTreeRoot", "catalog has no /StructTreeRoot")
		}
		langStr, ok := r.resolve(cat["Lang"]).(String)
		if !ok || strings.TrimSpace(decodeTextString(langStr)) == "" {
			add(-1, "PDF/A Level A requires a primary document /Lang", "catalog has no /Lang")
		}
	}
	// Disallowed actions & scripts across Catalog, Pages, and Annotations.
	checkPDFAActions(r, add)
	checkPDFAAnnotationFlags(r, add)

	// Every font on every page (including nested Form XObjects) must travel
	// with the file.
	checkPageFontsExtended(r, requireToUnicode, add)

	// PDF/A-3 (ISO 19005-3): every associated file in /AF must declare
	// /AFRelationship on its /Filespec and a MIME /Subtype on its
	// /EmbeddedFile stream.
	if wantPart == "3" {
		checkAF := func(page int, afRaw any) {
			if afRaw == nil {
				return
			}
			afArr, ok := r.resolve(afRaw).(Array)
			if !ok {
				add(page, "associated files /AF must be an array",
					"the /AF entry is not an array")
				return
			}
			for idx, entry := range afArr {
				spec, ok := r.resolve(entry).(Dict)
				if !ok {
					add(page, "every /AF entry must be a file specification dictionary",
						fmt.Sprintf("/AF[%d] is not a dictionary", idx))
					continue
				}
				label := fmt.Sprintf("/AF[%d]", idx)
				if s, ok := r.resolve(spec["UF"]).(String); ok {
					if dec := decodeTextString(s); dec != "" {
						label = fmt.Sprintf("/AF[%d] (%s)", idx, dec)
					}
				} else if s, ok := r.resolve(spec["F"]).(String); ok {
					if dec := decodeTextString(s); dec != "" {
						label = fmt.Sprintf("/AF[%d] (%s)", idx, dec)
					}
				}
				rel, ok := r.resolve(spec["AFRelationship"]).(Name)
				if !ok || strings.TrimSpace(string(rel)) == "" {
					add(page, "every PDF/A-3 associated file must declare /AFRelationship",
						fmt.Sprintf("%s has no /AFRelationship", label))
				}
				ef, ok := r.resolve(spec["EF"]).(Dict)
				if !ok || len(ef) == 0 {
					add(page, "every PDF/A-3 associated file must embed a file stream",
						fmt.Sprintf("%s has no /EF dictionary", label))
					continue
				}
				foundStream := false
				seenStreams := make(map[*rawStream]bool)
				for _, k := range sortedKeys(ef) {
					stm, ok := r.resolve(ef[k]).(*rawStream)
					if !ok || stm == nil {
						continue
					}
					foundStream = true
					if seenStreams[stm] {
						continue
					}
					seenStreams[stm] = true
					sub, ok := r.resolve(stm.dict["Subtype"]).(Name)
					if !ok || strings.TrimSpace(unescapeName(string(sub))) == "" {
						add(page, "every PDF/A-3 embedded file must declare a MIME /Subtype",
							fmt.Sprintf("%s /EF /%s has no /Subtype", label, k))
					}
				}
				if !foundStream {
					add(page, "every PDF/A-3 associated file must embed a file stream",
						fmt.Sprintf("%s /EF contains no EmbeddedFile stream", label))
				}
			}
		}
		if afRaw, exists := r.Catalog()["AF"]; exists {
			checkAF(-1, afRaw)
		}
		for page := 0; page < len(r.pages); page++ {
			if afRaw, exists := r.pages[page].dict["AF"]; exists {
				checkAF(page, afRaw)
			}
		}
	}
	return out
}

// fontIsEmbedded reports whether a font dictionary carries its program.
func fontIsEmbedded(r *Reader, dict Dict) bool {
	target := dict
	if r.resolve(dict["Subtype"]) == Name("Type0") {
		desc, ok := r.resolve(dict["DescendantFonts"]).(Array)
		if !ok || len(desc) == 0 {
			return false
		}
		if d, ok := r.resolve(desc[0]).(Dict); ok {
			target = d
		}
	}
	if r.resolve(target["Subtype"]) == Name("Type3") {
		// A Type 3 font's glyphs are content streams in the file, so it
		// is embedded by construction.
		return true
	}
	fd, ok := r.resolve(target["FontDescriptor"]).(Dict)
	if !ok {
		return false
	}
	for _, key := range []Name{"FontFile", "FontFile2", "FontFile3"} {
		if _, ok := r.resolve(fd[key]).(*rawStream); ok {
			return true
		}
	}
	return false
}

// fontHasToUnicode reports whether a font says what its glyphs mean.
func fontHasToUnicode(r *Reader, dict Dict) bool {
	if _, ok := r.resolve(dict["ToUnicode"]).(*rawStream); ok {
		return true
	}
	// A simple font with a standard encoding says what its codes mean
	// through the encoding instead, which the profile accepts.
	switch r.resolve(dict["Encoding"]) {
	case Name("WinAnsiEncoding"), Name("MacRomanEncoding"), Name("StandardEncoding"):
		return true
	}
	return false
}
