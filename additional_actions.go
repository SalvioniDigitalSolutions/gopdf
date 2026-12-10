package gopdf

import "fmt"

// Additional Actions (/AA) across Document Catalog, Pages, Annotations, and
// Interactive Form Fields (ISO 32000-1 §12.6.3, Tables 194–197).
//
// All structures are 100% passive PDF dictionary models: nothing ever executes
// JavaScript, launches processes, or initiates network I/O.

// CatalogActions holds document-level trigger actions from /Catalog /AA
// (ISO 32000-1 Table 197).
type CatalogActions struct {
	WillClose *Action // /WC — before closing the document
	WillSave  *Action // /WS — before saving the document
	DidSave   *Action // /DS — after saving the document
	WillPrint *Action // /WP — before printing the document
	DidPrint  *Action // /DP — after printing the document
}

func (a *CatalogActions) isEmpty() bool {
	return a == nil || (a.WillClose == nil && a.WillSave == nil && a.DidSave == nil && a.WillPrint == nil && a.DidPrint == nil)
}

func (a *CatalogActions) toDict(pageRef func(int) any) Dict {
	return a.toDictWith(pageRef, nil)
}

func (a *CatalogActions) toDictWith(pageRef func(int) any, layerRef func(string) any) Dict {
	if a.isEmpty() {
		return nil
	}
	d := Dict{}
	if a.WillClose != nil {
		d["WC"] = a.WillClose.toDictWith(pageRef, layerRef)
	}
	if a.WillSave != nil {
		d["WS"] = a.WillSave.toDictWith(pageRef, layerRef)
	}
	if a.DidSave != nil {
		d["DS"] = a.DidSave.toDictWith(pageRef, layerRef)
	}
	if a.WillPrint != nil {
		d["WP"] = a.WillPrint.toDictWith(pageRef, layerRef)
	}
	if a.DidPrint != nil {
		d["DP"] = a.DidPrint.toDictWith(pageRef, layerRef)
	}
	return d
}

// PageActions holds page-level trigger actions from a page dictionary's /AA
// entry (ISO 32000-1 Table 195).
type PageActions struct {
	Open  *Action // /O — when the page is opened
	Close *Action // /C — when the page is closed
}

func (a *PageActions) isEmpty() bool {
	return a == nil || (a.Open == nil && a.Close == nil)
}

func (a *PageActions) toDict(pageRef func(int) any) Dict {
	return a.toDictWith(pageRef, nil)
}

func (a *PageActions) toDictWith(pageRef func(int) any, layerRef func(string) any) Dict {
	if a.isEmpty() {
		return nil
	}
	d := Dict{}
	if a.Open != nil {
		d["O"] = a.Open.toDictWith(pageRef, layerRef)
	}
	if a.Close != nil {
		d["C"] = a.Close.toDictWith(pageRef, layerRef)
	}
	return d
}

// AnnotActions holds annotation-level trigger actions from an annotation's /AA
// dictionary (ISO 32000-1 Table 194).
type AnnotActions struct {
	Enter         *Action // /E  — cursor enters annotation active area
	Exit          *Action // /X  — cursor exits annotation active area
	Down          *Action // /D  — mouse button pressed inside annotation
	Up            *Action // /U  — mouse button released inside annotation
	Focus         *Action // /Fo — annotation receives input focus
	Blur          *Action // /Bl — annotation loses input focus
	PageOpen      *Action // /PO — page containing annotation is opened
	PageClose     *Action // /PC — page containing annotation is closed
	PageVisible   *Action // /PV — page containing annotation becomes visible
	PageInvisible *Action // /PI — page containing annotation is no longer visible
}

func (a *AnnotActions) isEmpty() bool {
	return a == nil || (a.Enter == nil && a.Exit == nil && a.Down == nil && a.Up == nil &&
		a.Focus == nil && a.Blur == nil && a.PageOpen == nil && a.PageClose == nil &&
		a.PageVisible == nil && a.PageInvisible == nil)
}

func (a *AnnotActions) toDict(pageRef func(int) any) Dict {
	return a.toDictWith(pageRef, nil)
}

func (a *AnnotActions) toDictWith(pageRef func(int) any, layerRef func(string) any) Dict {
	if a.isEmpty() {
		return nil
	}
	d := Dict{}
	if a.Enter != nil {
		d["E"] = a.Enter.toDictWith(pageRef, layerRef)
	}
	if a.Exit != nil {
		d["X"] = a.Exit.toDictWith(pageRef, layerRef)
	}
	if a.Down != nil {
		d["D"] = a.Down.toDictWith(pageRef, layerRef)
	}
	if a.Up != nil {
		d["U"] = a.Up.toDictWith(pageRef, layerRef)
	}
	if a.Focus != nil {
		d["Fo"] = a.Focus.toDictWith(pageRef, layerRef)
	}
	if a.Blur != nil {
		d["Bl"] = a.Blur.toDictWith(pageRef, layerRef)
	}
	if a.PageOpen != nil {
		d["PO"] = a.PageOpen.toDictWith(pageRef, layerRef)
	}
	if a.PageClose != nil {
		d["PC"] = a.PageClose.toDictWith(pageRef, layerRef)
	}
	if a.PageVisible != nil {
		d["PV"] = a.PageVisible.toDictWith(pageRef, layerRef)
	}
	if a.PageInvisible != nil {
		d["PI"] = a.PageInvisible.toDictWith(pageRef, layerRef)
	}
	return d
}

func cloneAnnotActionsForDoc(aa *AnnotActions, d *Document) *AnnotActions {
	if aa.isEmpty() {
		return nil
	}
	return &AnnotActions{
		Enter:         cloneActionWithDoc(aa.Enter, d),
		Exit:          cloneActionWithDoc(aa.Exit, d),
		Down:          cloneActionWithDoc(aa.Down, d),
		Up:            cloneActionWithDoc(aa.Up, d),
		Focus:         cloneActionWithDoc(aa.Focus, d),
		Blur:          cloneActionWithDoc(aa.Blur, d),
		PageOpen:      cloneActionWithDoc(aa.PageOpen, d),
		PageClose:     cloneActionWithDoc(aa.PageClose, d),
		PageVisible:   cloneActionWithDoc(aa.PageVisible, d),
		PageInvisible: cloneActionWithDoc(aa.PageInvisible, d),
	}
}

// FieldActions holds interactive form field trigger actions from a field's /AA
// dictionary (ISO 32000-1 Table 196).
type FieldActions struct {
	Keystroke *Action // /K — user modifies text or selection
	Format    *Action // /F — before the field is formatted for display
	Validate  *Action // /V — when the field's value is changed
	Calculate *Action // /C — recalculate value when another field changes
}

func (a *FieldActions) isEmpty() bool {
	return a == nil || (a.Keystroke == nil && a.Format == nil && a.Validate == nil && a.Calculate == nil)
}

func (a *FieldActions) toDict(pageRef func(int) any) Dict {
	return a.toDictWith(pageRef, nil)
}

func (a *FieldActions) toDictWith(pageRef func(int) any, layerRef func(string) any) Dict {
	if a.isEmpty() {
		return nil
	}
	d := Dict{}
	if a.Keystroke != nil {
		d["K"] = a.Keystroke.toDictWith(pageRef, layerRef)
	}
	if a.Format != nil {
		d["F"] = a.Format.toDictWith(pageRef, layerRef)
	}
	if a.Validate != nil {
		d["V"] = a.Validate.toDictWith(pageRef, layerRef)
	}
	if a.Calculate != nil {
		d["C"] = a.Calculate.toDictWith(pageRef, layerRef)
	}
	return d
}

// --- Readers ---

// CatalogActions reads the document catalog's /AA dictionary, or returns nil if
// none is present.
func (r *Reader) CatalogActions() *CatalogActions {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	aa, ok := r.resolve(cat["AA"]).(Dict)
	if !ok {
		return nil
	}
	out := &CatalogActions{
		WillClose: parseAction(r, aa["WC"]),
		WillSave:  parseAction(r, aa["WS"]),
		DidSave:   parseAction(r, aa["DS"]),
		WillPrint: parseAction(r, aa["WP"]),
		DidPrint:  parseAction(r, aa["DP"]),
	}
	if out.isEmpty() {
		return nil
	}
	return out
}

// PageActions reads the /AA dictionary on the 0-based page, or returns nil if
// none is present.
func (r *Reader) PageActions(page int) (*PageActions, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	aa, ok := r.resolve(r.pages[page].dict["AA"]).(Dict)
	if !ok {
		return nil, nil
	}
	out := &PageActions{
		Open:  parseAction(r, aa["O"]),
		Close: parseAction(r, aa["C"]),
	}
	if out.isEmpty() {
		return nil, nil
	}
	return out, nil
}

func parseAnnotActions(r *Reader, v any) *AnnotActions {
	aa, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	out := &AnnotActions{
		Enter:         parseAction(r, aa["E"]),
		Exit:          parseAction(r, aa["X"]),
		Down:          parseAction(r, aa["D"]),
		Up:            parseAction(r, aa["U"]),
		Focus:         parseAction(r, aa["Fo"]),
		Blur:          parseAction(r, aa["Bl"]),
		PageOpen:      parseAction(r, aa["PO"]),
		PageClose:     parseAction(r, aa["PC"]),
		PageVisible:   parseAction(r, aa["PV"]),
		PageInvisible: parseAction(r, aa["PI"]),
	}
	if out.isEmpty() {
		return nil
	}
	return out
}

func parseFieldActions(r *Reader, v any) *FieldActions {
	aa, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	out := &FieldActions{
		Keystroke: parseAction(r, aa["K"]),
		Format:    parseAction(r, aa["F"]),
		Validate:  parseAction(r, aa["V"]),
		Calculate: parseAction(r, aa["C"]),
	}
	if out.isEmpty() {
		return nil
	}
	return out
}

// --- Writers & Updaters ---

// SetCatalogActions sets document-level additional actions (/Catalog /AA).
// Pass nil to clear.
func (d *Document) SetCatalogActions(aa *CatalogActions) {
	if aa.isEmpty() {
		d.catalogActions = nil
		return
	}
	d.catalogActions = &CatalogActions{
		WillClose: cloneActionWithDoc(aa.WillClose, d),
		WillSave:  cloneActionWithDoc(aa.WillSave, d),
		DidSave:   cloneActionWithDoc(aa.DidSave, d),
		WillPrint: cloneActionWithDoc(aa.WillPrint, d),
		DidPrint:  cloneActionWithDoc(aa.DidPrint, d),
	}
}

// SetPageActions sets page-level additional actions (/Page /AA).
// Pass nil to clear.
func (p *Page) SetPageActions(aa *PageActions) {
	if aa.isEmpty() {
		p.pageActions = nil
		return
	}
	p.pageActions = &PageActions{
		Open:  cloneActionWithDoc(aa.Open, p.doc),
		Close: cloneActionWithDoc(aa.Close, p.doc),
	}
}

// SetCatalogActions sets or clears /Catalog /AA in an incremental update.
func (u *Updater) SetCatalogActions(aa *CatalogActions) error {
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	if aa.isEmpty() {
		delete(cat, "AA")
	} else {
		pageRefFn := func(idx int) any {
			if n, ok := u.r.pageObjectNumber(idx); ok {
				return u.refFor(n)
			}
			return nil
		}
		cat["AA"] = aa.toDictWith(pageRefFn, u.layerRefLookup())
	}
	u.set(catNum, cat)
	return nil
}

// SetPageActions sets or clears /AA on the 0-based page in an incremental update.
func (u *Updater) SetPageActions(page int, aa *PageActions) error {
	if page < 0 || page >= u.r.NumPages() {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	pNum, ok := u.r.pageObjectNumber(page)
	if !ok {
		return fmt.Errorf("gopdf: page %d is not an indirect object", page)
	}
	pDict := cloneDict(u.pageDict(pNum, page))
	if aa.isEmpty() {
		delete(pDict, "AA")
	} else {
		pageRefFn := func(idx int) any {
			if n, ok := u.r.pageObjectNumber(idx); ok {
				return u.refFor(n)
			}
			return nil
		}
		pDict["AA"] = aa.toDictWith(pageRefFn, u.layerRefLookup())
	}
	u.set(pNum, pDict)
	return nil
}
