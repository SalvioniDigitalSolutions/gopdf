package gopdf

import (
	"encoding/xml"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// validateFormValues checks every requested change against the document's
// fields before anything is modified.
func validateFormValues(widgets []*widget, values map[string]string) error {
	if len(widgets) == 0 && len(values) > 0 {
		return fmt.Errorf("gopdf: document has no interactive form fields")
	}
	byName := make(map[string]*FormField, len(widgets))
	// onStates collects the appearance states a button field's widgets can
	// be switched to; a value naming none of them would set /V to a state
	// no widget shows.
	onStates := make(map[string]map[string]bool)
	for _, w := range widgets {
		byName[w.field.Name] = w.field
		if w.onState != "" && (w.field.Type == FieldCheckbox || w.field.Type == FieldRadio) {
			if onStates[w.field.Name] == nil {
				onStates[w.field.Name] = make(map[string]bool)
			}
			onStates[w.field.Name][string(w.onState)] = true
		}
	}
	for name, value := range values {
		f, ok := byName[name]
		if !ok {
			return fmt.Errorf("gopdf: no form field named %q", name)
		}
		if f.ReadOnly {
			return fmt.Errorf("gopdf: form field %q is read-only", name)
		}
		switch f.Type {
		case FieldButton, FieldSignature:
			return fmt.Errorf("gopdf: form field %q is a %s and holds no value", name, f.Type)
		case FieldCheckbox, FieldRadio:
			if states := onStates[name]; value != "" && value != "Off" && len(states) > 0 && !states[value] {
				have := make([]string, 0, len(states))
				for s := range states {
					have = append(have, s)
				}
				sort.Strings(have)
				return fmt.Errorf("gopdf: %q is not a state of %s field %q (have %v)", value, f.Type, name, have)
			}
		case FieldText:
			if f.MaxLen > 0 && len([]rune(value)) > f.MaxLen {
				return fmt.Errorf("gopdf: value for %q is %d characters, but the field allows %d",
					name, len([]rune(value)), f.MaxLen)
			}
		case FieldChoice:
			if value == "" || len(f.Options) == 0 {
				break
			}
			vals := []string{value}
			if f.MultiSelect && strings.Contains(value, "\n") {
				vals = strings.Split(value, "\n")
			}
			for _, v := range vals {
				if v == "" {
					continue
				}
				found := false
				for _, opt := range f.Options {
					if opt == v {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("gopdf: %q is not an option of choice field %q (have %v)",
						v, name, f.Options)
				}
			}
		}
	}
	return nil
}

// FillFormInteractive fills the named fields and keeps the form editable:
// the output still has interactive fields, with the new values in place
// and freshly generated appearance streams so they display correctly
// before a viewer touches them.
//
// Use FillForm instead when the result should be final — flattening makes
// the values part of the page and stops the recipient changing them.
func (d *Document) FillFormInteractive(r *Reader, values map[string]string) (int, error) {
	widgets := r.formWidgets()
	if err := validateFormValues(widgets, values); err != nil {
		return 0, err
	}
	root, _ := r.resolve(r.trailer["Root"]).(Dict)
	acro, _ := r.resolve(root["AcroForm"]).(Dict)
	if acro == nil {
		if len(values) > 0 {
			return 0, fmt.Errorf("gopdf: document has no interactive form")
		}
		return 0, d.AppendPDF(r)
	}
	im := &importer{r: r, d: d, memo: d.importMemo(r)}

	// Copy the form definition: the field tree, the default appearance
	// and the default resources its /DA strings refer to.
	fieldsCopy, err := im.copy(acro["Fields"], 0)
	if err != nil {
		return 0, err
	}
	form := Dict{"Fields": fieldsCopy}
	for _, key := range []Name{"DA", "DR", "Q", "SigFlags", "CO"} {
		if v, ok := acro[key]; ok {
			cp, err := im.copy(v, 0)
			if err != nil {
				return 0, err
			}
			form[key] = cp
		}
	}

	filled := 0
	updatedFields := make(map[*FormField]bool)
	for _, w := range widgets {
		value, changed := values[w.field.Name]
		if !changed {
			continue
		}
		if err := im.applyFieldValue(w, value, acro, form); err != nil {
			return filled, err
		}
		if !updatedFields[w.field] {
			updatedFields[w.field] = true
			filled++
		}
	}

	// Rebuild the pages, carrying their widget annotations across.
	for i := 0; i < r.NumPages(); i++ {
		page, err := d.EditPage(r, i)
		if err != nil {
			return filled, err
		}
		annots, _ := r.resolve(r.pages[i].dict["Annots"]).(Array)
		for _, a := range annots {
			ad, ok := r.resolve(a).(Dict)
			if !ok {
				continue
			}
			if r.resolve(ad["Subtype"]) != Name("Widget") {
				continue
			}
			cp, err := im.copy(a, 0)
			if err != nil {
				return filled, err
			}
			// /P names the page the widget sits on; the annotation is
			// reachable through this page's /Annots, and the new page
			// object cannot be referenced from a copied dictionary.
			if dict := im.deref(cp); dict != nil {
				delete(dict, "P")
			}
			page.rawAnnots = append(page.rawAnnots, cp)
		}
	}
	d.acroForm = form
	return filled, nil
}

// deref returns the dictionary a copied value denotes, following a
// writer-side reference into the document's object table.
func (im *importer) deref(v any) Dict {
	switch t := v.(type) {
	case Dict:
		return t
	case rawRef:
		if int(t) < len(im.d.raw) {
			d, _ := im.d.raw[t].(Dict)
			return d
		}
	}
	return nil
}

// applyFieldValue writes a new value into the copied field and widget
// dictionaries, regenerating the widget's appearance where one is needed.
func (im *importer) applyFieldValue(w *widget, value string, acro, form Dict) error {
	fieldCopy := im.deref(mustCopy(im, w.fieldNode))
	widgetCopy := im.deref(mustCopy(im, w.widgetNode))
	if fieldCopy == nil {
		return fmt.Errorf("gopdf: cannot update form field %q", w.field.Name)
	}

	switch w.field.Type {
	case FieldCheckbox, FieldRadio:
		state := Name("Off")
		if value != "" && value != "Off" {
			// For a radio group only the widget whose own state matches
			// the value is switched on.
			if w.onState == "" || string(w.onState) == value {
				state = Name(value)
				if w.onState != "" {
					state = w.onState
				}
			}
		}
		fieldCopy["V"] = Name(valueOrOff(value))
		if widgetCopy != nil {
			widgetCopy["AS"] = state
		}
		return nil
	}

	if w.field.Type == FieldChoice && w.field.MultiSelect && strings.Contains(value, "\n") {
		delete(fieldCopy, "I")
		parts := strings.Split(value, "\n")
		var vArr, iArr Array
		for _, p := range parts {
			if p == "" {
				continue
			}
			vArr = append(vArr, String(textStringBytes(p)))
			for idx, opt := range w.field.Options {
				if opt == p {
					iArr = append(iArr, int64(idx))
					break
				}
			}
		}
		if len(vArr) == 0 {
			fieldCopy["V"] = String("")
		} else {
			fieldCopy["V"] = vArr
		}
		if len(iArr) > 0 {
			fieldCopy["I"] = iArr
		}
	} else if w.field.Type == FieldText && w.richText && isRichTextXHTML(value) {
		_, plain := parseRichTextXHTML(value, 12, Black)
		fieldCopy["V"] = String(textStringBytes(plain))
		fieldCopy["RV"] = String(textStringBytes(value))
	} else {
		fieldCopy["V"] = String(textStringBytes(value))
		if w.field.Type == FieldText {
			delete(fieldCopy, "RV")
		}
		if w.field.Type == FieldChoice {
			delete(fieldCopy, "I")
			for idx, opt := range w.field.Options {
				if opt == value {
					fieldCopy["I"] = Array{int64(idx)}
					break
				}
			}
		}
	}
	if widgetCopy == nil {
		return nil
	}
	ap, err := im.buildTextAppearance(w, value, acro, form)
	if err != nil {
		return err
	}
	if ap != nil {
		widgetCopy["AP"] = Dict{"N": ap}
	}
	return nil
}

// valueOrOff normalizes a button value to the name stored in /V.
func valueOrOff(value string) string {
	if value == "" {
		return "Off"
	}
	return value
}

func mustCopy(im *importer, node any) any {
	cp, err := im.copy(node, 0)
	if err != nil {
		return nil
	}
	return cp
}

// buildTextAppearance creates the form XObject a viewer draws for a text
// or choice field, matching the field's own default appearance.
func (im *importer) buildTextAppearance(w *widget, value string, acro, form Dict) (any, error) {
	width := w.rect[2] - w.rect[0]
	height := w.rect[3] - w.rect[1]
	if width <= 0 || height <= 0 {
		return nil, nil
	}
	font, size, color := parseDefaultAppearance(w.da)
	daName, daFontRef := im.defaultAppearanceFont(w.da, acro)

	// Measure with the real font where the form supplies one, so the
	// text is positioned and auto-sized the way a viewer would.
	measure := func(s string, at float64) float64 { return font.TextWidth(s, at) }
	if daFontRef != nil {
		if fi := im.fontInfoFor(daFontRef); fi != nil {
			measure = func(s string, at float64) float64 {
				codes, err := fi.encodeText(s)
				if err != nil {
					return font.TextWidth(s, at)
				}
				return fi.stringWidth(codes, 0, 0, at) / 1000 * at
			}
		}
	}
	displayVal := value
	if w.field.Password {
		displayVal = strings.Repeat("*", len([]rune(value)))
	}
	if size <= 0 {
		size = height * 0.66
		if size > 12 {
			size = 12
		}
		for size > 4 && measure(displayVal, size) > width-4 {
			size -= 0.5
		}
	}

	// Resource name and object for the appearance's own font dictionary.
	resFont := Dict{}
	name := daName
	if daFontRef != nil {
		resFont[Name(name)] = daFontRef
	} else {
		name = "GpHelv"
		resFont[Name(name)] = docFontRef(im.d.addFont(font))
	}

	var content strings.Builder
	// Paint /MK background (/BG) and border (/BC) when present on the widget.
	if wd, ok := im.r.resolve(w.widgetNode).(Dict); ok {
		if mk, ok := im.r.resolve(wd["MK"]).(Dict); ok {
			if bg := floatArray(im.r, mk["BG"]); len(bg) > 0 {
				rgb := componentsToRGB(bg, [3]float64{1, 1, 1})
				fmt.Fprintf(&content, "q %s %s %s rg 0 0 %s %s re f Q\n",
					fl(rgb[0]), fl(rgb[1]), fl(rgb[2]), fl(width), fl(height))
			}
			if bc := floatArray(im.r, mk["BC"]); len(bc) > 0 {
				rgb := componentsToRGB(bc, [3]float64{0, 0, 0})
				fmt.Fprintf(&content, "q %s %s %s RG 1 w 0.5 0.5 %s %s re S Q\n",
					fl(rgb[0]), fl(rgb[1]), fl(rgb[2]), fl(max(0, width-1)), fl(max(0, height-1)))
			}
		}
	}

	// The marked-content tags are what viewers look for when they decide
	// whether an appearance is theirs to regenerate.
	content.WriteString("/Tx BMC\nq\n")
	fmt.Fprintf(&content, "0 0 %s %s re W n\n", fl(width), fl(height))

	isListBox := w.field.Type == FieldChoice && !w.combo && len(w.field.Options) > 0
	switch {
	case w.field.Type == FieldText && w.richText && !w.field.Password && isRichTextXHTML(value):
		lines, _ := parseRichTextXHTML(value, size, color)
		renderRichTextRuns(&content, lines, width, height, w.quad, func(bold, italic bool) (string, *Font) {
			f, rName := richTextStandardFont(bold, italic)
			if _, ok := resFont[Name(rName)]; !ok {
				resFont[Name(rName)] = docFontRef(im.d.addFont(f))
			}
			return rName, f
		})

	case isListBox:
		selected := make(map[string]bool)
		if w.field.MultiSelect && strings.Contains(value, "\n") {
			for _, p := range strings.Split(value, "\n") {
				selected[p] = true
			}
		} else if value != "" {
			selected[value] = true
		}
		rowH := size * 1.25
		if rowH <= 0 {
			rowH = 12
		}
		for idx, opt := range w.field.Options {
			topY := height - float64(idx+1)*rowH
			if topY+rowH < 0 {
				break
			}
			if selected[opt] {
				fmt.Fprintf(&content, "q 0.78 0.87 0.98 rg 1 %s %s %s re f Q\n",
					fl(topY), fl(max(0, width-2)), fl(rowH))
			}
			fmt.Fprintf(&content, "BT\n/%s %s Tf\n%s rg\n2 %s Td\n(%s) Tj\nET\n",
				name, fl(size), color.components(), fl(topY+size*0.22),
				escapeString(winAnsiEncode(opt)))
		}

	case w.field.Comb && w.field.MaxLen > 0:
		cellW := width / float64(w.field.MaxLen)
		y := (height - size*0.72) / 2
		runes := []rune(displayVal)
		for i, r := range runes {
			if i >= w.field.MaxLen {
				break
			}
			ch := string(r)
			cw := measure(ch, size)
			cx := float64(i)*cellW + (cellW-cw)/2
			if cx < 0 {
				cx = 0
			}
			fmt.Fprintf(&content, "BT\n/%s %s Tf\n%s rg\n%s %s Td\n(%s) Tj\nET\n",
				name, fl(size), color.components(), fl(cx), fl(y),
				escapeString(winAnsiEncode(ch)))
		}

	case w.field.Multiline:
		leading := size * 1.2
		lines := wrapFormLines(displayVal, width-4, func(s string) float64 { return measure(s, size) })
		y := height - 2 - size
		for _, line := range lines {
			x := 2.0
			switch w.quad {
			case 1:
				x = (width - measure(line, size)) / 2
			case 2:
				x = width - 2 - measure(line, size)
			}
			if x < 2 {
				x = 2
			}
			fmt.Fprintf(&content, "BT\n/%s %s Tf\n%s rg\n%s %s Td\n(%s) Tj\nET\n",
				name, fl(size), color.components(), fl(x), fl(y),
				escapeString(winAnsiEncode(line)))
			y -= leading
		}

	default:
		x := 2.0
		switch w.quad {
		case 1:
			x = (width - measure(displayVal, size)) / 2
		case 2:
			x = width - 2 - measure(displayVal, size)
		}
		if x < 2 {
			x = 2
		}
		y := (height - size*0.72) / 2
		fmt.Fprintf(&content, "BT\n/%s %s Tf\n%s rg\n%s %s Td\n(%s) Tj\nET\n",
			name, fl(size), color.components(), fl(x), fl(y),
			escapeString(winAnsiEncode(displayVal)))
	}
	content.WriteString("Q\nEMC")

	data := []byte(content.String())
	dict := Dict{
		"Type": Name("XObject"), "Subtype": Name("Form"),
		"BBox":      Array{float64(0), float64(0), width, height},
		"Resources": Dict{"Font": resFont},
	}
	if im.d.Compress {
		compressed, err := flateCompress(data)
		if err != nil {
			return nil, err
		}
		data = compressed
		dict["Filter"] = Name("FlateDecode")
	}
	stream := &rawStream{dict: dict, data: data}
	rr := rawRef(len(im.d.raw))
	im.d.raw = append(im.d.raw, stream)
	return rr, nil
}

// defaultAppearanceFont resolves the font a /DA string names against the
// form's default resources, returning the resource name and a copy of the
// font object (nil when the form does not supply one).
func (im *importer) defaultAppearanceFont(da string, acro Dict) (string, any) {
	name := ""
	fields := strings.Fields(da)
	for i, tok := range fields {
		if tok == "Tf" && i >= 2 {
			name = strings.TrimPrefix(fields[i-2], "/")
		}
	}
	if name == "" {
		return "", nil
	}
	dr, ok := im.r.resolve(acro["DR"]).(Dict)
	if !ok {
		return name, nil
	}
	fonts, ok := im.r.resolve(dr["Font"]).(Dict)
	if !ok {
		return name, nil
	}
	entry, ok := fonts[Name(name)]
	if !ok {
		return name, nil
	}
	cp, err := im.copy(entry, 0)
	if err != nil {
		return name, nil
	}
	im.daFontSource = entry
	return name, cp
}

// fontInfoFor builds measurement tables for the form's default font.
func (im *importer) fontInfoFor(_ any) *fontInfo {
	if im.daFontSource == nil {
		return nil
	}
	dict, ok := im.r.resolve(im.daFontSource).(Dict)
	if !ok {
		return nil
	}
	fd := &fontDecoders{r: im.r, cache: map[Name]*fontDecoder{}}
	dec := &fontDecoder{}
	if im.r.resolve(dict["Subtype"]) == Name("Type0") {
		return nil // composite form fonts are rare; fall back to metrics
	}
	dec.encoding = fontEncoding(im.r, dict)
	_ = fd
	return newFontInfo(im.r, "DA", dict, dec)
}

func wrapFormLines(text string, maxW float64, measure func(string) float64) []string {
	if maxW <= 0 {
		return strings.Split(text, "\n")
	}
	var out []string
	for _, para := range strings.Split(text, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			out = append(out, "")
			continue
		}
		cur := words[0]
		for _, word := range words[1:] {
			cand := cur + " " + word
			if measure(cand) <= maxW {
				cur = cand
			} else {
				out = append(out, cur)
				cur = word
			}
		}
		out = append(out, cur)
	}
	return out
}

// --- AcroForm /RV Rich Text XHTML parsing & appearance rendering (§12.7.3.4) ---

type richTextStyle struct {
	bold   bool
	italic bool
	size   float64
	color  Color
}

type richTextRun struct {
	text  string
	style richTextStyle
}

type richTextLine struct {
	runs []richTextRun
}

func isRichTextXHTML(s string) bool {
	t := strings.TrimSpace(stripXMLDecl(s))
	if !strings.HasPrefix(t, "<") || !strings.Contains(t, ">") {
		return false
	}
	// Require a recognized XHTML element tag (ISO 32000-1 §12.7.3.4) so
	// literal values like "<none>" or "< 5 > 3" are never mangled as XHTML.
	rest := t[1:]
	i := 0
	for i < len(rest) && ((rest[i] >= 'a' && rest[i] <= 'z') || (rest[i] >= 'A' && rest[i] <= 'Z')) {
		i++
	}
	if i == 0 || i >= len(rest) {
		return false
	}
	switch rest[i] {
	case ' ', '\t', '\r', '\n', '>', '/':
	default:
		return false
	}
	switch strings.ToLower(rest[:i]) {
	case "html", "body", "p", "span", "b", "strong", "i", "em", "div", "br", "u", "sup", "sub":
		return true
	default:
		return false
	}
}

func richTextStandardFont(bold, italic bool) (*Font, string) {
	switch {
	case bold && italic:
		return HelveticaBoldOblique, "GpHelvBI"
	case bold:
		return HelveticaBold, "GpHelvB"
	case italic:
		return HelveticaOblique, "GpHelvI"
	default:
		return Helvetica, "GpHelv"
	}
}

// parseRichTextXHTML parses an AcroForm /RV XHTML rich text string into lines
// of styled runs (supporting <b>, <strong>, <i>, <em>, <p>, <br>, <span>, and
// inline CSS color, font-weight, font-style, and font-size).
func parseRichTextXHTML(xhtml string, baseSize float64, baseColor Color) ([]richTextLine, string) {
	if baseSize <= 0 {
		baseSize = 10
	}
	dec := xml.NewDecoder(strings.NewReader("<root>" + stripXMLDecl(xhtml) + "</root>"))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity

	styleStack := []richTextStyle{{size: baseSize, color: baseColor}}
	var lines []richTextLine
	var cur richTextLine
	var plain strings.Builder

	flushLine := func() {
		if len(cur.runs) > 0 {
			lines = append(lines, cur)
			cur = richTextLine{}
		}
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			tag := strings.ToLower(t.Name.Local)
			st := styleStack[len(styleStack)-1]
			switch tag {
			case "b", "strong":
				st.bold = true
			case "i", "em":
				st.italic = true
			case "p", "div":
				if len(cur.runs) > 0 {
					flushLine()
					plain.WriteByte('\n')
				}
			case "br":
				flushLine()
				plain.WriteByte('\n')
			}
			for _, attr := range t.Attr {
				if strings.EqualFold(attr.Name.Local, "style") {
					applyRichTextCSS(&st, attr.Value)
				}
			}
			styleStack = append(styleStack, st)
		case xml.EndElement:
			tag := strings.ToLower(t.Name.Local)
			if tag == "p" || tag == "div" {
				if len(cur.runs) > 0 {
					flushLine()
					plain.WriteByte('\n')
				}
			}
			if len(styleStack) > 1 {
				styleStack = styleStack[:len(styleStack)-1]
			}
		case xml.CharData:
			txt := string(t)
			if strings.TrimSpace(txt) == "" && len(cur.runs) == 0 {
				continue
			}
			txt = strings.ReplaceAll(txt, "\r\n", " ")
			txt = strings.ReplaceAll(txt, "\n", " ")
			if txt == "" {
				continue
			}
			st := styleStack[len(styleStack)-1]
			cur.runs = append(cur.runs, richTextRun{text: txt, style: st})
			plain.WriteString(txt)
		}
	}
	flushLine()
	return lines, strings.TrimSpace(plain.String())
}

func stripXMLDecl(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "<?xml") {
		if idx := strings.Index(s, "?>"); idx >= 0 {
			return s[idx+2:]
		}
	}
	return s
}

func applyRichTextCSS(st *richTextStyle, css string) {
	for _, decl := range strings.Split(css, ";") {
		colon := strings.IndexByte(decl, ':')
		if colon < 0 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(decl[:colon]))
		v := strings.TrimSpace(decl[colon+1:])
		vl := strings.ToLower(v)
		switch k {
		case "font-weight":
			if vl == "bold" || vl == "bolder" || vl == "700" || vl == "800" || vl == "900" {
				st.bold = true
			} else if vl == "normal" || vl == "400" {
				st.bold = false
			}
		case "font-style":
			if vl == "italic" || vl == "oblique" {
				st.italic = true
			} else if vl == "normal" {
				st.italic = false
			}
		case "font-size":
			numStr := strings.TrimSuffix(strings.TrimSuffix(vl, "pt"), "px")
			if sz, err := strconv.ParseFloat(strings.TrimSpace(numStr), 64); err == nil && sz > 0 && sz <= 144 {
				st.size = sz
			}
		case "color":
			if c, ok := parseRichTextColor(vl); ok {
				st.color = c
			}
		}
	}
}

func parseRichTextColor(v string) (Color, bool) {
	switch v {
	case "black":
		return Black, true
	case "white":
		return White, true
	case "red":
		return Color{R: 255, G: 0, B: 0}, true
	case "green":
		return Color{R: 0, G: 128, B: 0}, true
	case "blue":
		return Color{R: 0, G: 0, B: 255}, true
	case "gray", "grey":
		return Color{R: 128, G: 128, B: 128}, true
	}
	if strings.HasPrefix(v, "#") {
		hex := v[1:]
		if len(hex) == 3 {
			r, err1 := strconv.ParseUint(hex[0:1], 16, 8)
			g, err2 := strconv.ParseUint(hex[1:2], 16, 8)
			b, err3 := strconv.ParseUint(hex[2:3], 16, 8)
			if err1 == nil && err2 == nil && err3 == nil {
				return Color{R: uint8(r * 17), G: uint8(g * 17), B: uint8(b * 17)}, true
			}
		} else if len(hex) == 6 {
			r, err1 := strconv.ParseUint(hex[0:2], 16, 8)
			g, err2 := strconv.ParseUint(hex[2:4], 16, 8)
			b, err3 := strconv.ParseUint(hex[4:6], 16, 8)
			if err1 == nil && err2 == nil && err3 == nil {
				return Color{R: uint8(r), G: uint8(g), B: uint8(b)}, true
			}
		}
	}
	if strings.HasPrefix(v, "rgb(") && strings.HasSuffix(v, ")") {
		parts := strings.Split(v[4:len(v)-1], ",")
		if len(parts) == 3 {
			r, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			g, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
			b, err3 := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
			if err1 == nil && err2 == nil && err3 == nil {
				return Color{
					R: uint8(clamp01(r/255)*255 + 0.5),
					G: uint8(clamp01(g/255)*255 + 0.5),
					B: uint8(clamp01(b/255)*255 + 0.5),
				}, true
			}
		}
	}
	return Color{}, false
}

func renderRichTextRuns(b *strings.Builder, lines []richTextLine, width, height float64, quad int,
	getFont func(bold, italic bool) (resName string, font *Font)) {
	if len(lines) == 0 {
		return
	}
	// Compute starting baseline y.
	firstSize := 10.0
	for _, r := range lines[0].runs {
		if r.style.size > firstSize {
			firstSize = r.style.size
		}
	}
	y := height - 2 - firstSize
	if len(lines) == 1 && height < firstSize*2.2 {
		y = (height - firstSize*0.72) / 2
	}
	for _, line := range lines {
		lineW := 0.0
		maxSz := 10.0
		for _, run := range line.runs {
			_, f := getFont(run.style.bold, run.style.italic)
			lineW += f.TextWidth(run.text, run.style.size)
			if run.style.size > maxSz {
				maxSz = run.style.size
			}
		}
		x := 2.0
		switch quad {
		case 1:
			x = (width - lineW) / 2
		case 2:
			x = width - 2 - lineW
		}
		if x < 2 {
			x = 2
		}
		for _, run := range line.runs {
			resName, f := getFont(run.style.bold, run.style.italic)
			fmt.Fprintf(b, "BT\n/%s %s Tf\n%s rg\n%s %s Td\n(%s) Tj\nET\n",
				resName, fl(run.style.size), run.style.color.components(),
				fl(x), fl(y), escapeString(winAnsiEncode(run.text)))
			x += f.TextWidth(run.text, run.style.size)
		}
		y -= maxSz * 1.25
	}
}
