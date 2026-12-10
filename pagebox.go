package gopdf

import (
	"fmt"
	"math"
)

// Page boundaries and user-space scaling (ISO 32000-1 §14.11.2, Table 30).

// Box is a PDF rectangle in page user-space coordinates [LLX LLY URX URY]
// (origin at bottom-left, y growing upward).
type Box struct {
	LLX, LLY, URX, URY float64
}

// BoxFromTopLeft converts a rectangle in gopdf's top-left page coordinates
// into a PDF Box for a page of height pageHeight.
func BoxFromTopLeft(pageHeight, x, y, w, h float64) Box {
	return Box{
		LLX: x,
		LLY: pageHeight - (y + h),
		URX: x + w,
		URY: pageHeight - y,
	}.Normalized()
}

// Normalized returns b with LLX <= URX and LLY <= URY.
func (b Box) Normalized() Box {
	if b.LLX > b.URX {
		b.LLX, b.URX = b.URX, b.LLX
	}
	if b.LLY > b.URY {
		b.LLY, b.URY = b.URY, b.LLY
	}
	return b
}

// Width returns the horizontal extent of b.
func (b Box) Width() float64 { return math.Abs(b.URX - b.LLX) }

// Height returns the vertical extent of b.
func (b Box) Height() float64 { return math.Abs(b.URY - b.LLY) }

// Intersect returns the overlap of b and other. If they do not overlap,
// the returned box has zero width or height.
func (b Box) Intersect(other Box) Box {
	a, c := b.Normalized(), other.Normalized()
	out := Box{
		LLX: math.Max(a.LLX, c.LLX),
		LLY: math.Max(a.LLY, c.LLY),
		URX: math.Min(a.URX, c.URX),
		URY: math.Min(a.URY, c.URY),
	}
	if out.URX < out.LLX {
		out.URX = out.LLX
	}
	if out.URY < out.LLY {
		out.URY = out.LLY
	}
	return out
}

func (b Box) array() Array {
	n := b.Normalized()
	return Array{n.LLX, n.LLY, n.URX, n.URY}
}

func boxFromArr4(a [4]float64) Box {
	return Box{LLX: a[0], LLY: a[1], URX: a[2], URY: a[3]}.Normalized()
}

// PageBoxes describes a page's five boundary boxes and UserUnit scaling
// factor (ISO 32000-1 §14.11.2). Optional boxes are nil when omitted in
// the file; use EffectiveCropBox/EffectiveBleedBox/EffectiveTrimBox/
// EffectiveArtBox to apply the specification's default inheritance rules.
type PageBoxes struct {
	MediaBox Box
	CropBox  *Box
	BleedBox *Box
	TrimBox  *Box
	ArtBox   *Box
	// UserUnit is the size of default user space units in multiples of
	// 1/72 inch (default 1.0).
	UserUnit float64
}

// EffectiveCropBox returns CropBox intersected with MediaBox, or MediaBox
// when CropBox is absent.
func (pb PageBoxes) EffectiveCropBox() Box {
	if pb.CropBox == nil {
		return pb.MediaBox.Normalized()
	}
	clipped := pb.MediaBox.Intersect(*pb.CropBox)
	if clipped.Width() <= 0 || clipped.Height() <= 0 {
		return pb.MediaBox.Normalized()
	}
	return clipped
}

// EffectiveBleedBox returns BleedBox, defaulting to EffectiveCropBox.
func (pb PageBoxes) EffectiveBleedBox() Box {
	if pb.BleedBox != nil {
		return pb.BleedBox.Normalized()
	}
	return pb.EffectiveCropBox()
}

// EffectiveTrimBox returns TrimBox, defaulting to EffectiveCropBox.
func (pb PageBoxes) EffectiveTrimBox() Box {
	if pb.TrimBox != nil {
		return pb.TrimBox.Normalized()
	}
	return pb.EffectiveCropBox()
}

// EffectiveArtBox returns ArtBox, defaulting to EffectiveCropBox.
func (pb PageBoxes) EffectiveArtBox() Box {
	if pb.ArtBox != nil {
		return pb.ArtBox.Normalized()
	}
	return pb.EffectiveCropBox()
}

// PageBoxes returns the boundary boxes and UserUnit of page (0-based).
func (r *Reader) PageBoxes(page int) (PageBoxes, error) {
	if page < 0 || page >= len(r.pages) {
		return PageBoxes{}, fmt.Errorf("gopdf: page %d out of range (document has %d pages)",
			page, len(r.pages))
	}
	pi := r.pages[page]
	pb := PageBoxes{
		MediaBox: boxFromArr4(pi.mediaBox),
		UserUnit: pi.userUnit,
	}
	if pb.UserUnit <= 0 {
		pb.UserUnit = 1
	}
	if pi.cropBox != nil {
		b := boxFromArr4(*pi.cropBox)
		pb.CropBox = &b
	}
	readOpt := func(key Name) *Box {
		if a := r.mediaBox(pi.dict[key]); a != nil {
			b := boxFromArr4(*a)
			return &b
		}
		return nil
	}
	pb.BleedBox = readOpt("BleedBox")
	pb.TrimBox = readOpt("TrimBox")
	pb.ArtBox = readOpt("ArtBox")
	return pb, nil
}

// PageUserUnit returns the /UserUnit scaling factor of page (default 1.0).
func (r *Reader) PageUserUnit(page int) (float64, error) {
	pb, err := r.PageBoxes(page)
	if err != nil {
		return 0, err
	}
	return pb.UserUnit, nil
}

func (b Box) isFinite() bool {
	return isFiniteFloat(b.LLX) && isFiniteFloat(b.LLY) && isFiniteFloat(b.URX) && isFiniteFloat(b.URY)
}

// SetCropBox sets the page's /CropBox (visible area when displayed or printed).
func (p *Page) SetCropBox(b Box) {
	if !b.isFinite() {
		return
	}
	n := b.Normalized()
	p.cropBox = &n
}

// SetBleedBox sets the page's /BleedBox (clipping region for production output).
func (p *Page) SetBleedBox(b Box) {
	if !b.isFinite() {
		return
	}
	n := b.Normalized()
	p.bleedBox = &n
}

// SetTrimBox sets the page's /TrimBox (intended dimensions of the finished page).
func (p *Page) SetTrimBox(b Box) {
	if !b.isFinite() {
		return
	}
	n := b.Normalized()
	p.trimBox = &n
}

// SetArtBox sets the page's /ArtBox (extent of the page's meaningful content).
func (p *Page) SetArtBox(b Box) {
	if !b.isFinite() {
		return
	}
	n := b.Normalized()
	p.artBox = &n
}

// SetUserUnit sets the page's /UserUnit scaling factor (in multiples of 1/72 inch).
// Non-finite or non-positive values reset to the default (1.0).
func (p *Page) SetUserUnit(u float64) {
	if isFiniteFloat(u) && u > 0 {
		p.userUnit = u
	} else {
		p.userUnit = 0
	}
}

// hasInheritedCropBox reports whether any ancestor /Pages node defines /CropBox.
func (u *Updater) hasInheritedCropBox(pageDict Dict) bool {
	seen := make(map[Ref]bool)
	cur := pageDict["Parent"]
	for depth := 0; cur != nil && depth < 64; depth++ {
		if ref, ok := cur.(Ref); ok {
			if seen[ref] {
				break
			}
			seen[ref] = true
		}
		pd, ok := u.resolveForEdit(cur).(Dict)
		if !ok {
			break
		}
		if u.r.mediaBox(u.resolveForEdit(pd["CropBox"])) != nil {
			return true
		}
		cur = pd["Parent"]
	}
	return false
}

// SetPageBoxes updates the boundary boxes and (when positive) UserUnit of
// page (0-based) via incremental update.
func (u *Updater) SetPageBoxes(page int, pb PageBoxes) error {
	if page < 0 || page >= u.r.NumPages() {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	if !pb.MediaBox.isFinite() {
		return fmt.Errorf("gopdf: MediaBox contains non-finite coordinates")
	}
	for name, b := range map[string]*Box{
		"CropBox":  pb.CropBox,
		"BleedBox": pb.BleedBox,
		"TrimBox":  pb.TrimBox,
		"ArtBox":   pb.ArtBox,
	} {
		if b != nil && !b.isFinite() {
			return fmt.Errorf("gopdf: %s contains non-finite coordinates", name)
		}
	}
	if !isFiniteFloat(pb.UserUnit) {
		return fmt.Errorf("gopdf: UserUnit must be finite, got %g", pb.UserUnit)
	}
	num, ok := u.r.pageObjectNumber(page)
	if !ok {
		return fmt.Errorf("gopdf: page %d is not an indirect object", page)
	}
	d := cloneDict(u.pageDict(num, page))
	if pb.MediaBox.Width() > 0 && pb.MediaBox.Height() > 0 {
		d["MediaBox"] = pb.MediaBox.array()
	}
	setOpt := func(key Name, b *Box) {
		if b != nil {
			d[key] = b.array()
		} else {
			delete(d, key)
		}
	}
	if pb.CropBox != nil {
		d["CropBox"] = pb.CropBox.array()
	} else if u.hasInheritedCropBox(d) {
		// /CropBox is inheritable from parent /Pages nodes (ISO 32000-1 Table 30);
		// override it explicitly with the effective MediaBox so the inherited crop
		// is cleared on this page without affecting sibling pages.
		if pb.MediaBox.Width() > 0 && pb.MediaBox.Height() > 0 {
			d["CropBox"] = pb.MediaBox.array()
		} else if mb := u.r.mediaBox(u.resolveForEdit(d["MediaBox"])); mb != nil {
			d["CropBox"] = boxFromArr4(*mb).array()
		} else {
			d["CropBox"] = boxFromArr4(u.r.pages[page].mediaBox).array()
		}
	} else {
		delete(d, "CropBox")
	}
	setOpt("BleedBox", pb.BleedBox)
	setOpt("TrimBox", pb.TrimBox)
	setOpt("ArtBox", pb.ArtBox)
	if pb.UserUnit > 0 && pb.UserUnit != 1 {
		d["UserUnit"] = pb.UserUnit
	} else if pb.UserUnit == 1 {
		delete(d, "UserUnit")
	}
	u.set(num, d)
	return nil
}

// SetPageUserUnit sets /UserUnit on page (0-based) via incremental update.
func (u *Updater) SetPageUserUnit(page int, unit float64) error {
	if !isFiniteFloat(unit) || unit <= 0 {
		return fmt.Errorf("gopdf: UserUnit must be positive and finite, got %g", unit)
	}
	if unit == 1 {
		return u.SetPageEntry(page, "UserUnit", nil)
	}
	return u.SetPageEntry(page, "UserUnit", unit)
}
