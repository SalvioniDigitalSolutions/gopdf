package gopdf

import (
	"fmt"
	"strings"
	"unicode/utf16"
)

// FieldOptions configures a form field being added to a page. The zero
// value is valid: a left-aligned, black, auto-sized Helvetica field with
// a thin grey border and no initial value.
type FieldOptions struct {
	// Value is the field's initial value. For a checkbox or radio button
	// use the Selected flag instead.
	Value string
	// Font and FontSize set the text appearance. A zero FontSize means
	// the text is sized to fit the field.
	Font     *Font
	FontSize float64
	// Color is the text colour.
	Color Color
	// Align sets the horizontal alignment of the value.
	Align Align
	// MaxLen limits a text field to a number of characters; 0 is
	// unlimited.
	MaxLen int
	// Multiline makes a text field accept line breaks.
	Multiline bool
	// Password masks text input (ISO 32000-1 Table 228 bit 14).
	Password bool
	// Comb divides a text field into MaxLen equal-width cells (Table 228 bit 25).
	Comb bool
	// MultiSelect permits multiple selections in a list box (Table 230 bit 22).
	MultiSelect bool
	// RichText sets /RV rich text string and the RichText flag (bit 26).
	RichText string
	// Caption sets /MK /CA normal caption text on buttons/widgets.
	Caption string
	// Action attaches an /A action dictionary to the widget (e.g. pushbutton).
	Action *Action
	// ReadOnly and Required set the corresponding field flags.
	ReadOnly, Required bool
	// Border is the colour of the field's outline. Set NoBorder to omit
	// it entirely.
	Border   Color
	NoBorder bool
	// Background fills the field when non-nil.
	Background *Color
	// Tooltip is the text a viewer shows on hover.
	Tooltip string
	// Selected marks a checkbox or radio button as initially chosen.
	Selected bool
	// AdditionalActions attaches optional passive /AA field trigger actions (§12.6.3).
	AdditionalActions *FieldActions
	// SignatureLock attaches a /Lock field-locking dictionary (Table 233) on signature fields.
	SignatureLock *FieldMDP
}

func (o FieldOptions) font() *Font {
	if o.Font != nil {
		return o.Font
	}
	return Helvetica
}

func (o FieldOptions) borderColor() (Color, bool) {
	if o.NoBorder {
		return Color{}, false
	}
	if o.Border == (Color{}) {
		return Gray(128), true // a visible default rather than invisible black
	}
	return o.Border, true
}

// acroField is a form field this library authors.
type acroField struct {
	name      string
	ftype     Name
	da        string
	flags     int
	maxLen    int
	options   []string
	value     string
	richText  string
	caption   string
	action    *Action
	tooltip   string
	aa        *FieldActions
	seedValue *SignatureSeedValue
	sigLock   *FieldMDP
	widgets   []*acroWidget

	num int // object number, assigned at write time
}

// acroWidget is one on-page control belonging to a field.
type acroWidget struct {
	page  *Page
	rect  [4]float64 // PDF coordinates
	fonts []int      // document font indexes used by the appearances
	// states maps an appearance state to its content stream. A text or
	// choice field has the single state "".
	states  map[string][]byte
	order   []string
	onState string
	current string

	num    int
	apNums map[string]int
	// structParent is the widget's /StructParent key in a tagged
	// document, or 0 for none; assigned at write time.
	structParent int
}

// addField registers a new field, rejecting a name already in use.
func (d *Document) addField(f *acroField) error {
	for _, existing := range d.acroFields {
		if existing.name == f.name {
			return fmt.Errorf("gopdf: a form field named %q already exists", f.name)
		}
	}
	d.acroFields = append(d.acroFields, f)
	return nil
}

func (d *Document) findField(name string) *acroField {
	for _, f := range d.acroFields {
		if f.name == name {
			return f
		}
	}
	return nil
}

// fieldFlags builds the /Ff value from the common options.
func fieldFlags(o FieldOptions) int {
	flags := 0
	if o.ReadOnly {
		flags |= 1
	}
	if o.Required {
		flags |= 2
	}
	return flags
}

// pdfRect converts a top-left rectangle on the page to PDF coordinates.
func (p *Page) pdfRect(x, y, w, h float64) [4]float64 {
	ox, oy := 0.0, 0.0
	top := p.h
	if p.mediaBox != nil {
		ox, oy = p.mediaBox[0], p.mediaBox[1]
		top = p.mediaBox[3]
		_ = oy
	}
	return [4]float64{ox + x, top - y - h, ox + x + w, top - y}
}

// AddTextField adds an interactive text field with its top-left corner at
// (x, y). The document becomes an interactive form.
func (p *Page) AddTextField(name string, x, y, w, h float64, opts FieldOptions) error {
	if name == "" {
		return fmt.Errorf("gopdf: a form field needs a name")
	}
	if w <= 0 || h <= 0 {
		return fmt.Errorf("gopdf: form field %q has an empty rectangle", name)
	}
	if opts.MaxLen > 0 && len([]rune(opts.Value)) > opts.MaxLen {
		return fmt.Errorf("gopdf: initial value for %q exceeds its MaxLen of %d",
			name, opts.MaxLen)
	}
	flags := fieldFlags(opts)
	if opts.Multiline {
		flags |= 1 << 12
	}
	if opts.Password {
		flags |= 1 << 13
	}
	if opts.Comb {
		if opts.MaxLen <= 0 {
			return fmt.Errorf("gopdf: comb text field %q requires MaxLen > 0", name)
		}
		flags |= 1 << 24
	}
	if opts.RichText != "" {
		flags |= 1 << 25
	}
	return p.addTextLike(name, "Tx", x, y, w, h, opts, flags, nil)
}

// AddListBox adds a scrollable list box (/FT /Ch without Combo flag,
// ISO 32000-1 §12.7.4.4). Set opts.MultiSelect for multi-selection.
func (p *Page) AddListBox(name string, x, y, w, h float64, options []string, opts FieldOptions) error {
	if name == "" {
		return fmt.Errorf("gopdf: a list box needs a name")
	}
	if w <= 0 || h <= 0 {
		return fmt.Errorf("gopdf: list box %q has an empty rectangle", name)
	}
	if len(options) == 0 {
		return fmt.Errorf("gopdf: list box %q needs at least one option", name)
	}
	flags := fieldFlags(opts)
	if opts.MultiSelect {
		flags |= 1 << 21
	}
	font := opts.font()
	fontIdx := p.doc.addFont(font)
	size := opts.FontSize
	if size <= 0 {
		size = 10
	}
	da := fmt.Sprintf("/F%d %s Tf %s rg", fontIdx+1, fl(size), opts.Color.components())
	var b strings.Builder
	b.WriteString("q\n")
	fieldFrame(&b, w, h, opts)
	fmt.Fprintf(&b, "1 1 %s %s re W n\n", fl(maxF(1, w-2)), fl(maxF(1, h-2)))
	b.WriteString("BT\n")
	fmt.Fprintf(&b, "/F%d %s Tf\n%s rg\n", fontIdx+1, fl(size), opts.Color.components())
	yPos := h - size - 2
	for _, opt := range options {
		if yPos < 1 {
			break
		}
		fmt.Fprintf(&b, "1 0 0 1 3 %s Tm %s\n", fl(yPos), encodeDocTextOp(p.doc, font, fontIdx, opt))
		yPos -= size * 1.25
	}
	b.WriteString("ET\nQ")
	field := &acroField{
		name: name, ftype: "Ch", da: da, flags: flags,
		options: options, value: opts.Value, tooltip: opts.Tooltip,
		aa: opts.AdditionalActions, action: opts.Action, caption: opts.Caption,
	}
	field.widgets = []*acroWidget{{
		page:   p,
		rect:   p.pdfRect(x, y, w, h),
		fonts:  []int{fontIdx},
		states: map[string][]byte{"": []byte(b.String())},
		order:  []string{""},
		apNums: map[string]int{},
	}}
	return p.doc.addField(field)
}

// AddPushButton adds an interactive pushbutton form field (/FT /Btn with
// Pushbutton flag 1<<16, ISO 32000-1 §12.7.4.2.2) displaying label and
// triggering optional action.
func (p *Page) AddPushButton(name string, x, y, w, h float64, label string, action *Action, opts FieldOptions) error {
	if name == "" {
		return fmt.Errorf("gopdf: a pushbutton needs a name")
	}
	if w <= 0 || h <= 0 {
		return fmt.Errorf("gopdf: pushbutton %q has an empty rectangle", name)
	}
	font := opts.font()
	fontIdx := p.doc.addFont(font)
	size := opts.FontSize
	if size <= 0 {
		size = h * 0.52
		if size > 12 {
			size = 12
		}
		if size < 6 {
			size = 6
		}
	}
	bg := Gray(230)
	if opts.Background == nil {
		opts.Background = &bg
	}
	var b strings.Builder
	b.WriteString("q\n")
	fieldFrame(&b, w, h, opts)
	if label != "" {
		tw := font.TextWidth(label, size)
		tx := maxF(2, (w-tw)/2)
		ty := (h - size*0.72) / 2
		fmt.Fprintf(&b, "BT\n/F%d %s Tf\n%s rg\n%s %s Td\n%s\nET\n",
			fontIdx+1, fl(size), opts.Color.components(), fl(tx), fl(ty),
			encodeDocTextOp(p.doc, font, fontIdx, label))
	}
	b.WriteString("Q")
	if action == nil {
		action = opts.Action
	}
	caption := label
	if caption == "" {
		caption = opts.Caption
	}
	field := &acroField{
		name: name, ftype: "Btn", flags: fieldFlags(opts) | (1 << 16),
		da:      fmt.Sprintf("/F%d %s Tf %s rg", fontIdx+1, fl(size), opts.Color.components()),
		tooltip: opts.Tooltip, caption: caption, action: action,
		aa: opts.AdditionalActions,
	}
	field.widgets = []*acroWidget{{
		page:   p,
		rect:   p.pdfRect(x, y, w, h),
		fonts:  []int{fontIdx},
		states: map[string][]byte{"": []byte(b.String())},
		order:  []string{""},
		apNums: map[string]int{},
	}}
	return p.doc.addField(field)
}

// SetCalculationOrder sets /AcroForm /CO to the ordered list of form field
// names whose /AA /C calculation actions should run in sequence (ISO 32000-1
// §12.7.2, Table 218).
func (d *Document) SetCalculationOrder(fieldNames ...string) {
	d.calcOrder = append([]string(nil), fieldNames...)
}

// AddChoiceField adds a drop-down list of the given options.
func (p *Page) AddChoiceField(name string, x, y, w, h float64, options []string, opts FieldOptions) error {
	if name == "" {
		return fmt.Errorf("gopdf: a form field needs a name")
	}
	if w <= 0 || h <= 0 {
		return fmt.Errorf("gopdf: form field %q has an empty rectangle", name)
	}
	if len(options) == 0 {
		return fmt.Errorf("gopdf: choice field %q needs at least one option", name)
	}
	if opts.Value != "" {
		found := false
		for _, o := range options {
			if o == opts.Value {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("gopdf: %q is not one of the options of choice field %q",
				opts.Value, name)
		}
	}
	// Combo box, so the value shows even when the list is closed.
	flags := fieldFlags(opts) | 1<<17
	return p.addTextLike(name, "Ch", x, y, w, h, opts, flags, options)
}

// addTextLike creates a text or choice field, which share an appearance.
func (p *Page) addTextLike(name string, ftype Name, x, y, w, h float64,
	opts FieldOptions, flags int, options []string) error {

	font := opts.font()
	if opts.Font == nil && (p.doc.pdfa != "" || p.doc.pdfua != "") {
		for _, f := range p.doc.fonts {
			if f != nil && f.ttf != nil {
				font = f
				break
			}
		}
	}
	fontIdx := p.doc.addFont(font)
	displayVal := opts.Value
	if opts.Password {
		displayVal = strings.Repeat("*", len([]rune(opts.Value)))
	}
	size := opts.FontSize
	if size <= 0 {
		size = h * 0.62
		if size > 12 {
			size = 12
		}
		if !opts.Multiline {
			for size > 4 && displayVal != "" && font.TextWidth(displayVal, size) > w-4 {
				size -= 0.5
			}
		}
	}
	da := fmt.Sprintf("/F%d %s Tf %s rg", fontIdx+1, fl(size), opts.Color.components())

	val := opts.Value
	if val == "" && opts.RichText != "" {
		_, val = parseRichTextXHTML(opts.RichText, size, opts.Color)
	}
	field := &acroField{
		name: name, ftype: ftype, da: da, flags: flags,
		maxLen: opts.MaxLen, options: options, value: val,
		richText: opts.RichText, caption: opts.Caption, action: opts.Action,
		tooltip: opts.Tooltip, aa: opts.AdditionalActions,
	}
	widgetFonts := []int{fontIdx}
	var ap []byte
	if opts.RichText != "" && !opts.Password {
		var b strings.Builder
		b.WriteString("/Tx BMC\nq\n")
		fieldFrame(&b, w, h, opts)
		fmt.Fprintf(&b, "1 1 %s %s re W n\n", fl(w-2), fl(h-2))
		lines, _ := parseRichTextXHTML(opts.RichText, size, opts.Color)
		seenFont := map[int]bool{fontIdx: true}
		renderRichTextRuns(&b, lines, w, h, int(opts.Align), func(bold, italic bool) (string, *Font) {
			f, _ := richTextStandardFont(bold, italic)
			idx := p.doc.addFont(f)
			if !seenFont[idx] {
				seenFont[idx] = true
				widgetFonts = append(widgetFonts, idx)
			}
			return fmt.Sprintf("F%d", idx+1), f
		})
		b.WriteString("Q\nEMC")
		ap = []byte(b.String())
	} else {
		ap = textFieldAppearance(p.doc, w, h, size, fontIdx, font, opts)
	}
	field.widgets = []*acroWidget{{
		page:   p,
		rect:   p.pdfRect(x, y, w, h),
		fonts:  widgetFonts,
		states: map[string][]byte{"": ap},
		order:  []string{""},
		apNums: map[string]int{},
	}}
	return p.doc.addField(field)
}

// AddCheckbox adds a square checkbox with its top-left corner at (x, y).
func (p *Page) AddCheckbox(name string, x, y, size float64, opts FieldOptions) error {
	if name == "" {
		return fmt.Errorf("gopdf: a form field needs a name")
	}
	if size <= 0 {
		return fmt.Errorf("gopdf: checkbox %q has an empty rectangle", name)
	}
	value := "Off"
	if opts.Selected {
		value = "Yes"
	}
	// PDF/A and PDF/UA forbid unembedded Standard-14 fonts such as ZapfDingbats;
	// render a crisp self-contained vector checkmark appearance instead.
	if p.doc.pdfa != "" || p.doc.pdfua != "" {
		field := &acroField{
			name: name, ftype: "Btn", flags: fieldFlags(opts),
			da:      fmt.Sprintf("%s rg", opts.Color.components()),
			value:   value,
			tooltip: opts.Tooltip,
		}
		off, on := vectorCheckboxAppearances(size, opts)
		field.widgets = []*acroWidget{{
			page:    p,
			rect:    p.pdfRect(x, y, size, size),
			states:  map[string][]byte{"Off": off, "Yes": on},
			order:   []string{"Off", "Yes"},
			onState: "Yes",
			current: value,
			apNums:  map[string]int{},
		}}
		return p.doc.addField(field)
	}
	dingbats := p.doc.addFont(ZapfDingbats)
	field := &acroField{
		name: name, ftype: "Btn", flags: fieldFlags(opts),
		da:      fmt.Sprintf("/F%d 0 Tf %s rg", dingbats+1, opts.Color.components()),
		value:   value,
		tooltip: opts.Tooltip,
		aa:      opts.AdditionalActions,
	}
	off, on := checkboxAppearances(size, dingbats, opts)
	field.widgets = []*acroWidget{{
		page:    p,
		rect:    p.pdfRect(x, y, size, size),
		fonts:   []int{dingbats},
		states:  map[string][]byte{"Off": off, "Yes": on},
		order:   []string{"Off", "Yes"},
		onState: "Yes",
		current: value,
		apNums:  map[string]int{},
	}}
	return p.doc.addField(field)
}

// AddRadioButton adds one button of a radio group. Call it once per
// choice, with the same group name and a distinct value; only the button
// whose value matches the group's selection is filled in.
func (p *Page) AddRadioButton(group, value string, x, y, size float64, opts FieldOptions) error {
	if group == "" || value == "" {
		return fmt.Errorf("gopdf: a radio button needs a group name and a value")
	}
	if value == "Off" {
		return fmt.Errorf("gopdf: %q is reserved for the unselected state", value)
	}
	if size <= 0 {
		return fmt.Errorf("gopdf: radio button %q has an empty rectangle", value)
	}
	field := p.doc.findField(group)
	if field == nil {
		field = &acroField{
			name: group, ftype: "Btn",
			// Radio, and buttons in a set turn each other off.
			flags:   fieldFlags(opts) | 1<<15 | 1<<14,
			da:      fmt.Sprintf("%s rg", opts.Color.components()),
			value:   "Off",
			tooltip: opts.Tooltip,
			aa:      opts.AdditionalActions,
		}
		if err := p.doc.addField(field); err != nil {
			return err
		}
	} else if field.ftype != "Btn" || field.flags&(1<<15) == 0 {
		return fmt.Errorf("gopdf: form field %q is not a radio group", group)
	}
	for _, w := range field.widgets {
		if w.onState == value {
			return fmt.Errorf("gopdf: radio group %q already has a button %q", group, value)
		}
	}
	if opts.Selected {
		for _, w := range field.widgets {
			w.current = "Off"
		}
		field.value = value
		// One button of a group is on at a time: selecting this one turns
		// off any button selected before it, so /AS agrees with /V.
		for _, w := range field.widgets {
			w.current = "Off"
		}
	}
	off, on := radioAppearances(size, opts)
	current := "Off"
	if opts.Selected {
		current = value
	}
	field.widgets = append(field.widgets, &acroWidget{
		page:    p,
		rect:    p.pdfRect(x, y, size, size),
		states:  map[string][]byte{"Off": off, value: on},
		order:   []string{"Off", value},
		onState: value,
		current: current,
		apNums:  map[string]int{},
	})
	return nil
}

// --- appearance streams ---

// fieldFrame draws a field's background and border, and clips to it.
func fieldFrame(b *strings.Builder, w, h float64, opts FieldOptions) {
	if bg := opts.Background; bg != nil {
		fmt.Fprintf(b, "%s rg 0 0 %s %s re f\n", bg.components(), fl(w), fl(h))
	}
	if border, ok := opts.borderColor(); ok {
		fmt.Fprintf(b, "%s RG 1 w 0.5 0.5 %s %s re S\n",
			border.components(), fl(w-1), fl(h-1))
	}
}

// splitFieldLines splits a multi-line field value at its line breaks
// (CR, LF or CRLF).
func splitFieldLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

// encodeDocTextOp encodes s as a PDF text-showing operator (Tj or TJ) for font
// registered at fontIdx on doc, recording glyph usage for embedded TrueType
// fonts so their subset and /ToUnicode tables include every rendered glyph.
// Kerning from the font is applied through a TJ array.
func encodeDocTextOp(doc *Document, font *Font, fontIdx int, s string) string {
	return encodeDocText(doc, font, fontIdx, s, true)
}

// encodeFieldText encodes s like encodeDocTextOp but without kerning, as a
// single Tj, which is how viewers lay out a variable-text field value.
func encodeFieldText(doc *Document, fontIdx int, font *Font, s string) string {
	return encodeDocText(doc, font, fontIdx, s, false)
}

func encodeDocText(doc *Document, font *Font, fontIdx int, s string, kern bool) string {
	if font.type3 != nil {
		return "(" + string(escapeString(font.type3.encode(s))) + ") Tj"
	}
	if font.ttf == nil {
		return "(" + string(escapeString(winAnsiEncode(s))) + ") Tj"
	}
	if s == "" {
		return "() Tj"
	}
	t := font.ttf
	usage := doc.glyphUsage(fontIdx)
	useUTF16Codes := font.customCMap != "" || (font.predefCMap != "" &&
		font.predefCMap != "Identity-H" && font.predefCMap != "Identity-V")
	var b strings.Builder
	b.Grow(len(s)*4 + 8)
	b.WriteString("[<")
	kerned := false
	prev, first := uint16(0), true
	for _, r := range s {
		gid := t.cmap[r]
		if kern && !first {
			if k := t.toEm(t.kerning(prev, gid)); k != 0 {
				fmt.Fprintf(&b, "> %d <", -k)
				kerned = true
			}
		}
		if useUTF16Codes {
			if r > 0xFFFF {
				r1, r2 := utf16.EncodeRune(r)
				fmt.Fprintf(&b, "%04X%04X", uint16(r1), uint16(r2))
			} else {
				fmt.Fprintf(&b, "%04X", uint16(r))
			}
		} else {
			fmt.Fprintf(&b, "%04X", gid)
		}
		if _, ok := usage[gid]; !ok {
			usage[gid] = r
		}
		prev, first = gid, false
	}
	if !kerned {
		// No adjustments: a plain hex string shown with Tj.
		return b.String()[1:] + "> Tj"
	}
	b.WriteString(">] TJ")
	return b.String()
}

func textFieldAppearance(doc *Document, w, h, size float64, fontIdx int, font *Font, opts FieldOptions) []byte {
	var b strings.Builder
	b.WriteString("/Tx BMC\nq\n")
	fieldFrame(&b, w, h, opts)
	displayVal := opts.Value
	if opts.Password {
		displayVal = strings.Repeat("*", len([]rune(opts.Value)))
	}
	if displayVal != "" {
		// Clip so an over-long value cannot spill outside the field.
		fmt.Fprintf(&b, "1 1 %s %s re W n\n", fl(maxF(0, w-2)), fl(maxF(0, h-2)))
		alignX := func(line string) float64 {
			x := 2.0
			switch opts.Align {
			case AlignCenter:
				x = (w - font.TextWidth(line, size)) / 2
			case AlignRight:
				x = w - 2 - font.TextWidth(line, size)
			}
			if x < 2 {
				x = 2
			}
			return x
		}
		switch {
		case opts.Comb && opts.MaxLen > 0:
			cellW := w / float64(opts.MaxLen)
			y := (h - size*0.72) / 2
			runes := []rune(displayVal)
			for i, r := range runes {
				if i >= opts.MaxLen {
					break
				}
				ch := string(r)
				cw := font.TextWidth(ch, size)
				cx := float64(i)*cellW + (cellW-cw)/2
				if cx < 0 {
					cx = 0
				}
				fmt.Fprintf(&b, "BT\n/F%d %s Tf\n%s rg\n%s %s Td\n%s\nET\n",
					fontIdx+1, fl(size), opts.Color.components(), fl(cx), fl(y),
					encodeFieldText(doc, fontIdx, font, ch))
			}
		case opts.Multiline:
			// Each line break starts a new line and long lines wrap at
			// word boundaries; a value never goes into one Tj with its
			// newlines.
			leading := size * 1.2
			measure := func(s string) float64 { return font.TextWidth(s, size) }
			y := h - 2 - size
			for _, para := range splitFieldLines(displayVal) {
				for _, line := range wrapFormLines(para, w-4, measure) {
					if line != "" {
						fmt.Fprintf(&b, "BT\n/F%d %s Tf\n%s rg\n%s %s Td\n%s\nET\n",
							fontIdx+1, fl(size), opts.Color.components(), fl(alignX(line)), fl(y),
							encodeFieldText(doc, fontIdx, font, line))
					}
					y -= leading
				}
			}
		default:
			y := (h - size*0.72) / 2
			fmt.Fprintf(&b, "BT\n/F%d %s Tf\n%s rg\n%s %s Td\n%s\nET\n",
				fontIdx+1, fl(size), opts.Color.components(), fl(alignX(displayVal)), fl(y),
				encodeFieldText(doc, fontIdx, font, displayVal))
		}
	}
	b.WriteString("Q\nEMC")
	return []byte(b.String())
}

func checkboxAppearances(size float64, dingbats int, opts FieldOptions) (off, on []byte) {
	var b strings.Builder
	b.WriteString("q\n")
	fieldFrame(&b, size, size, opts)
	b.WriteString("Q")
	off = []byte(b.String())

	b.Reset()
	b.WriteString("q\n")
	fieldFrame(&b, size, size, opts)
	mark := size * 0.8
	// ZapfDingbats '4' is a check mark, present in every viewer.
	fmt.Fprintf(&b, "BT\n/F%d %s Tf\n%s rg\n%s %s Td\n(4) Tj\nET\nQ",
		dingbats+1, fl(mark), opts.Color.components(),
		fl(size*0.15), fl(size*0.2))
	on = []byte(b.String())
	return off, on
}

func vectorCheckboxAppearances(size float64, opts FieldOptions) (off, on []byte) {
	var b strings.Builder
	b.WriteString("q\n")
	fieldFrame(&b, size, size, opts)
	b.WriteString("Q")
	off = []byte(b.String())

	b.Reset()
	b.WriteString("q\n")
	fieldFrame(&b, size, size, opts)
	sw := size * 0.14
	if sw < 1.0 {
		sw = 1.0
	}
	fmt.Fprintf(&b, "%s RG %s w 1 J 1 j %s %s m %s %s l %s %s l S\nQ",
		opts.Color.components(), fl(sw),
		fl(size*0.20), fl(size*0.48),
		fl(size*0.42), fl(size*0.24),
		fl(size*0.80), fl(size*0.76))
	on = []byte(b.String())
	return off, on
}

func radioAppearances(size float64, opts FieldOptions) (off, on []byte) {
	r := size/2 - 0.5
	cx, cy := size/2, size/2
	circle := func(b *strings.Builder, radius float64, op string) {
		k := radius * kappa
		fmt.Fprintf(b, "%s %s m\n", fl(cx+radius), fl(cy))
		fmt.Fprintf(b, "%s %s %s %s %s %s c\n", fl(cx+radius), fl(cy+k), fl(cx+k), fl(cy+radius), fl(cx), fl(cy+radius))
		fmt.Fprintf(b, "%s %s %s %s %s %s c\n", fl(cx-k), fl(cy+radius), fl(cx-radius), fl(cy+k), fl(cx-radius), fl(cy))
		fmt.Fprintf(b, "%s %s %s %s %s %s c\n", fl(cx-radius), fl(cy-k), fl(cx-k), fl(cy-radius), fl(cx), fl(cy-radius))
		fmt.Fprintf(b, "%s %s %s %s %s %s c\n%s\n", fl(cx+k), fl(cy-radius), fl(cx+radius), fl(cy-k), fl(cx+radius), fl(cy), op)
	}

	var b strings.Builder
	b.WriteString("q\n")
	if bg := opts.Background; bg != nil {
		fmt.Fprintf(&b, "%s rg\n", bg.components())
		circle(&b, r, "f")
	}
	if border, ok := opts.borderColor(); ok {
		fmt.Fprintf(&b, "%s RG 1 w\n", border.components())
		circle(&b, r, "S")
	}
	b.WriteString("Q")
	off = []byte(b.String())

	b.Reset()
	b.WriteString(string(off[:len(off)-1])) // reuse the frame, drop the trailing Q
	fmt.Fprintf(&b, "%s rg\n", opts.Color.components())
	circle(&b, r*0.5, "f")
	b.WriteString("Q")
	on = []byte(b.String())
	return off, on
}
