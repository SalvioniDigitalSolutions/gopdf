package gopdf

import (
	"fmt"
	"strings"
)

// resourceSet holds the object numbers assigned to a document's drawing
// resources — fonts, images, graphics states, gradients and form
// XObjects — and knows how to write both the objects themselves and the
// dictionary entries that name them.
//
// It is shared by the two writing paths: Document.WriteTo, which builds a
// file from scratch, and Updater, which appends drawing resources to an
// existing one.
type resourceSet struct {
	d               *Document
	fontNums        []fontRefs
	imageNums       []int
	smaskNums       []int
	gsNums          []int
	shadingNums     []int
	shadingFuncNums []int
	xobjNums        []int
	patternNums     []int
	shadePatNums    []int
	spotNums        []int
	iccNums         []int
	iccStreamNums   []int
	customCSNums    []int
}

// allocResources assigns an object number to every resource, using the
// caller's allocator so the numbers fit whatever file is being written.
func (d *Document) allocResources(alloc func() int) *resourceSet {
	rs := &resourceSet{
		d:               d,
		fontNums:        make([]fontRefs, len(d.fonts)),
		imageNums:       make([]int, len(d.images)),
		smaskNums:       make([]int, len(d.images)),
		gsNums:          make([]int, len(d.alphas)),
		shadingNums:     make([]int, len(d.shadings)),
		shadingFuncNums: make([]int, len(d.shadings)),
		xobjNums:        make([]int, len(d.xobjects)),
		patternNums:     make([]int, len(d.patterns)),
		shadePatNums:    make([]int, len(d.shadingPatterns)),
		spotNums:        make([]int, len(d.spotColors)),
		iccNums:         make([]int, len(d.iccSpaces)),
		iccStreamNums:   make([]int, len(d.iccSpaces)),
		customCSNums:    make([]int, len(d.customCS)),
	}
	for i, f := range d.fonts {
		rs.fontNums[i] = fontRefs{font: alloc()}
		if f.ttf != nil {
			rs.fontNums[i].cid = alloc()
			rs.fontNums[i].descriptor = alloc()
			rs.fontNums[i].fontFile = alloc()
			rs.fontNums[i].toUnicode = alloc()
			if f.customCMap != "" {
				rs.fontNums[i].cmapStream = alloc()
			}
		} else if f.type3 != nil {
			rs.fontNums[i].notdefProc = alloc()
			rs.fontNums[i].charProcs = make([]int, len(f.type3.order))
			for j := range f.type3.order {
				rs.fontNums[i].charProcs[j] = alloc()
			}
			rs.fontNums[i].toUnicode = alloc()
		}
	}
	for i, img := range d.images {
		rs.imageNums[i] = alloc()
		if img.smask != nil {
			rs.smaskNums[i] = alloc()
		}
	}
	for i := range d.alphas {
		rs.gsNums[i] = alloc()
	}
	for i, s := range d.shadings {
		rs.shadingNums[i] = alloc()
		if s.kind != 4 && s.kind != 5 && s.kind != 6 && s.kind != 7 {
			rs.shadingFuncNums[i] = alloc()
		}
	}
	for i := range d.xobjects {
		rs.xobjNums[i] = alloc()
	}
	for i := range d.patterns {
		rs.patternNums[i] = alloc()
	}
	for i := range d.shadingPatterns {
		rs.shadePatNums[i] = alloc()
	}
	for i := range d.spotColors {
		rs.spotNums[i] = alloc()
	}
	for i := range d.iccSpaces {
		rs.iccStreamNums[i] = alloc()
		rs.iccNums[i] = alloc()
	}
	for i := range d.customCS {
		rs.customCSNums[i] = alloc()
	}
	return rs
}

// fontObjNum returns the object number of a font, for appearance streams
// and other places that reference one directly.
func (rs *resourceSet) fontObjNum(idx int) int {
	if idx < len(rs.fontNums) {
		return rs.fontNums[idx].font
	}
	return 0
}

// write emits every resource object.
func (rs *resourceSet) write(ow *offsetWriter, ctx *writeCtx,
	beginObj func(int), endObj func()) error {

	d := rs.d
	for i, f := range d.fonts {
		if f.type3 != nil {
			if err := d.writeType3Font(ow, f.type3, rs.fontNums[i], beginObj, endObj); err != nil {
				return err
			}
			continue
		}
		if f.ttf == nil {
			beginObj(rs.fontNums[i].font)
			ow.printf("<< /Type /Font /Subtype /Type1 /BaseFont /%s", f.name)
			if f.winAnsi {
				ow.str(" /Encoding /WinAnsiEncoding")
			}
			ow.str(" >>\n")
			endObj()
			continue
		}
		if err := d.writeEmbeddedFont(ow, f, rs.fontNums[i], d.fontUsage[i], beginObj, endObj); err != nil {
			return err
		}
	}

	for i, img := range d.images {
		beginObj(rs.imageNums[i])
		// Images are always streams and stay top-level (never packed into /ObjStm),
		// so any strings in their dictionaries use normal per-object encryption.
		ow.skipStrEncrypt = false
		bpc := 8
		if img.ccittG4 || img.jbig2 {
			bpc = 1
		}
		extra := fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /%s /BitsPerComponent %d ",
			img.width, img.height, img.colorSpace, bpc)
		if img.smask != nil {
			extra += fmt.Sprintf("/SMask %d 0 R ", rs.smaskNums[i])
		}
		if len(img.alternates) > 0 {
			var ab strings.Builder
			ab.WriteString("/Alternates [")
			for j, alt := range img.alternates {
				if j > 0 {
					ab.WriteString(" ")
				}
				fmt.Fprintf(&ab, "<< /Image %d 0 R /DefaultForPrinting %v >>",
					rs.imageNums[alt.imgIndex], alt.defaultForPrinting)
			}
			ab.WriteString("] ")
			extra += ab.String()
		}
		if img.invert {
			extra += "/Decode [1 0 1 0 1 0 1 0] "
		}
		if img.opi != nil {
			var ob strings.Builder
			ob.WriteString("/OPI ")
			writeValue(&ob, img.opi.toVersionDict(), ctx)
			ob.WriteString(" ")
			extra += ob.String()
		}
		if img.dct {
			// JPEG data is embedded as-is and must not be
			// double-compressed (but is still encrypted).
			extra += "/Filter /DCTDecode "
			if err := ow.writeStream(extra, img.data, false); err != nil {
				return err
			}
		} else if img.ccittG4 {
			extra += fmt.Sprintf("/Filter /CCITTFaxDecode /DecodeParms << /K -1 /Columns %d /Rows %d /EndOfBlock true >> ",
				img.width, img.height)
			if err := ow.writeStream(extra, img.data, false); err != nil {
				return err
			}
		} else if img.jbig2 {
			extra += "/Filter /JBIG2Decode "
			if err := ow.writeStream(extra, img.data, false); err != nil {
				return err
			}
		} else if img.jpx {
			extra += "/Filter /JPXDecode "
			if err := ow.writeStream(extra, img.data, false); err != nil {
				return err
			}
		} else if err := ow.writeStream(extra, img.data, d.Compress); err != nil {
			return err
		}
		endObj()

		if img.smask != nil {
			beginObj(rs.smaskNums[i])
			extra := fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 ",
				img.width, img.height)
			if err := ow.writeStream(extra, img.smask, d.Compress); err != nil {
				return err
			}
			endObj()
		}
	}

	for i, a := range d.alphas {
		beginObj(rs.gsNums[i])
		ow.printf("<< /Type /ExtGState /ca %s /CA %s", fl(a.fill), fl(a.stroke))
		if a.blend != "" && a.blend != BlendNormal {
			ow.str(" /BM ")
			writeName(ow, Name(a.blend))
		}
		if a.blackPtComp != "" {
			ow.str(" /UseBlackPtComp ")
			writeName(ow, Name(a.blackPtComp))
		}
		if a.hasOP {
			ow.printf(" /op %v /OP %v /OPM %d", a.opFill, a.opStroke, a.opMode)
		}
		if a.hasSmoothness {
			ow.printf(" /SM %s", fl(a.smoothness))
		}
		if a.hasStrokeAdj {
			ow.printf(" /SA %v", a.strokeAdj)
		}
		if a.hasTR {
			if a.trGamma <= 0 {
				ow.str(" /TR /Identity")
			} else {
				ow.printf(" /TR << /FunctionType 2 /Domain [0 1] /C0 [0] /C1 [1] /N %s >>", fl(a.trGamma))
			}
		}
		if a.hasBG {
			if a.bgGamma <= 0 {
				ow.str(" /BG /Identity")
			} else {
				ow.printf(" /BG << /FunctionType 2 /Domain [0 1] /C0 [0] /C1 [1] /N %s >>", fl(a.bgGamma))
			}
		}
		if a.hasUCR {
			if a.ucrGamma <= 0 {
				ow.str(" /UCR /Identity")
			} else {
				ow.printf(" /UCR << /FunctionType 2 /Domain [0 1] /C0 [0] /C1 [1] /N %s >>", fl(a.ucrGamma))
			}
		}
		if a.htRawRef > 0 {
			ow.printf(" /HT %d 0 R", ctx.ref(rawRef(a.htRawRef-1)))
		}
		if a.hasHTO {
			ow.printf(" /HTO [%s %s]", fl(a.htoX), fl(a.htoY))
		}
		if a.smaskMode == -1 {
			ow.str(" /SMask /None")
		} else if a.smaskMode > 0 && a.smaskXOIdx >= 0 && a.smaskXOIdx < len(rs.xobjNums) {
			sub := "Luminosity"
			if a.smaskMode == 2 {
				sub = "Alpha"
			}
			ow.printf(" /SMask << /Type /Mask /S /%s /G %d 0 R", sub, rs.xobjNums[a.smaskXOIdx])
			if a.smaskHasBC {
				ow.printf(" /BC [%s]", a.smaskBC.components())
			}
			if a.smaskTRGamma > 0 {
				ow.printf(" /TR << /FunctionType 2 /Domain [0 1] /C0 [0] /C1 [1] /N %s >>", fl(a.smaskTRGamma))
			}
			ow.str(" >>")
		}
		if a.hasAIS {
			ow.printf(" /AIS %v", a.ais)
		}
		if a.hasTK {
			ow.printf(" /TK %v", a.tk)
		}
		ow.str(" >>\n")
		endObj()
	}

	for i, s := range d.shadings {
		beginObj(rs.shadingNums[i])
		if err := d.writeShading(ow, s, rs.shadingFuncNums[i]); err != nil {
			return err
		}
		endObj()
		if s.kind == 1 {
			beginObj(rs.shadingFuncNums[i])
			extra := "/FunctionType 4 /Domain [0 1 0 1] /Range [0 1 0 1 0 1] "
			if err := ow.writeStream(extra, s.psProg, d.Compress); err != nil {
				return err
			}
			endObj()
		} else if s.kind == 10 {
			beginObj(rs.shadingFuncNums[i])
			extra := fmt.Sprintf("/FunctionType 0 /Domain [0 1] /Range [0 1 0 1 0 1] /Size [%d] /BitsPerSample 8 /Order %d ",
				s.sampleCount, s.sampleOrder)
			if err := ow.writeStream(extra, s.sampleStream, d.Compress); err != nil {
				return err
			}
			endObj()
		} else if s.kind != 4 && s.kind != 5 && s.kind != 6 && s.kind != 7 {
			beginObj(rs.shadingFuncNums[i])
			ow.str(shadingFunction(s) + "\n")
			endObj()
		}
	}

	for i, sc := range d.spotColors {
		beginObj(rs.spotNums[i])
		ow.str("[/Separation ")
		writeName(ow, Name(sc.name))
		ow.printf(" /DeviceCMYK << /FunctionType 2 /Domain [0 1] /C0 [0 0 0 0] /C1 [%s %s %s %s] /N 1 >>]\n",
			fl(sc.fallback[0]), fl(sc.fallback[1]), fl(sc.fallback[2]), fl(sc.fallback[3]))
		endObj()
	}

	for i, icc := range d.iccSpaces {
		beginObj(rs.iccStreamNums[i])
		extra := fmt.Sprintf("/N %d /Alternate /%s ", icc.nComponents, icc.alternate)
		if err := ow.writeStream(extra, icc.profile, d.Compress); err != nil {
			return err
		}
		endObj()
		beginObj(rs.iccNums[i])
		ow.printf("[/ICCBased %d 0 R]\n", rs.iccStreamNums[i])
		endObj()
	}

	for i, ccs := range d.customCS {
		beginObj(rs.customCSNums[i])
		writeValue(ow, ccs.def, ctx)
		ow.str("\n")
		endObj()
	}

	for i, pat := range d.patterns {
		beginObj(rs.patternNums[i])
		paintType := 1
		if pat.uncolored {
			paintType = 2
		}
		var extra strings.Builder
		fmt.Fprintf(&extra, "/Type /Pattern /PatternType 1 /PaintType %d /TilingType 1 /BBox [0 0 %s %s] /XStep %s /YStep %s /Resources << %s >> ",
			paintType, fl(pat.w), fl(pat.h), fl(pat.w), fl(pat.h), rs.subResourceDict(-1))
		if err := ow.writeStream(extra.String(), pat.content, d.Compress); err != nil {
			return err
		}
		endObj()
	}

	for i, sp := range d.shadingPatterns {
		beginObj(rs.shadePatNums[i])
		ow.printf("<< /Type /Pattern /PatternType 2 /Shading %d 0 R >>\n", rs.shadingNums[sp.shadingIdx])
		endObj()
	}

	for i, xo := range d.xobjects {
		beginObj(rs.xobjNums[i])
		ow.skipStrEncrypt = false
		var extra strings.Builder
		fmt.Fprintf(&extra, "/Type /XObject /Subtype /Form /BBox [%s %s %s %s] ",
			fl(xo.bbox[0]), fl(xo.bbox[1]), fl(xo.bbox[2]), fl(xo.bbox[3]))
		if xo.useDocResources {
			fmt.Fprintf(&extra, "/Resources << %s >> ", rs.subResourceDict(i))
		} else if xo.resources != nil {
			extra.WriteString("/Resources ")
			writeValue(&extra, xo.resources, ctx)
			extra.WriteString(" ")
		}
		if xo.group != nil {
			extra.WriteString("/Group ")
			writeValue(&extra, xo.group, ctx)
			extra.WriteString(" ")
		}
		if xo.refDict != nil {
			extra.WriteString("/Ref ")
			writeValue(&extra, xo.refDict, ctx)
			extra.WriteString(" ")
		}
		if err := ow.writeStream(extra.String(), xo.content, d.Compress); err != nil {
			return err
		}
		endObj()
	}
	return nil
}

// subResourceDict builds a self-contained resource dictionary for patterns
// (maxXObj = -1) or transparency group Form XObjects (maxXObj = index, so a
// group may reference earlier nested groups without cyclic references).
func (rs *resourceSet) subResourceDict(maxXObj int) string {
	var b strings.Builder
	b.WriteString("/ProcSet [/PDF /Text /ImageB /ImageC]")
	if e := rs.entries("", "Font"); e != "" {
		fmt.Fprintf(&b, " /Font <<%s >>", e)
	}
	var xobjs strings.Builder
	for i, num := range rs.imageNums {
		fmt.Fprintf(&xobjs, " /I%d %d 0 R", i+1, num)
	}
	for i := 0; i < maxXObj && i < len(rs.xobjNums); i++ {
		fmt.Fprintf(&xobjs, " /X%d %d 0 R", i+1, rs.xobjNums[i])
	}
	if xobjs.Len() > 0 {
		fmt.Fprintf(&b, " /XObject <<%s >>", xobjs.String())
	}
	for _, cat := range []string{"ExtGState", "Shading", "ColorSpace"} {
		if e := rs.entries("", cat); e != "" {
			fmt.Fprintf(&b, " /%s <<%s >>", cat, e)
		}
	}
	if maxXObj >= 0 {
		if e := rs.entries("", "Pattern"); e != "" {
			fmt.Fprintf(&b, " /Pattern <<%s >>", e)
		}
	}
	return b.String()
}

func (d *Document) writeType3Font(ow *offsetWriter, t3 *Type3Font, refs fontRefs,
	beginObj func(int), endObj func()) error {
	// Always emit a valid empty /.notdef CharProc for code 0 so unmapped runes
	// (including any glyphs beyond the 255-code Type 3 limit) never reference
	// a missing glyph procedure.
	beginObj(refs.notdefProc)
	if err := ow.writeStream("", []byte("0 0 d0\n"), d.Compress); err != nil {
		return err
	}
	endObj()
	// Write each glyph CharProc stream first.
	for i, g := range t3.order {
		beginObj(refs.charProcs[i])
		if err := ow.writeStream("", g.stream, d.Compress); err != nil {
			return err
		}
		endObj()
	}
	// Write /ToUnicode CMap stream.
	beginObj(refs.toUnicode)
	if err := ow.writeStream("", t3.buildType3ToUnicode(), d.Compress); err != nil {
		return err
	}
	endObj()

	// Build widths array & Encoding /Differences from 0..lastCode (with code 0
	// mapped to /.notdef).
	firstCode, lastCode := 0, 0
	byCode := make(map[int]*type3Glyph, len(t3.order))
	for _, g := range t3.order {
		c := int(g.code)
		byCode[c] = g
		if c > lastCode {
			lastCode = c
		}
	}
	scale := 1.0 / t3.unitsPerEm
	beginObj(refs.font)
	ow.printf("<< /Type /Font /Subtype /Type3 /Name /%s /FontBBox [0 0 %s %s] /FontMatrix [%s 0 0 %s 0 0]",
		t3.font.name, fl(t3.unitsPerEm), fl(t3.unitsPerEm), fl(scale), fl(scale))
	ow.printf(" /CharProcs << /.notdef %d 0 R", refs.notdefProc)
	for i, g := range t3.order {
		ow.printf(" /%s %d 0 R", g.name, refs.charProcs[i])
	}
	ow.str(" >> /Encoding << /Type /Encoding /Differences [ 0 /.notdef")
	for c := 1; c <= lastCode; c++ {
		if g, ok := byCode[c]; ok {
			ow.printf(" %d /%s", c, g.name)
		}
	}
	ow.printf(" ] >> /FirstChar %d /LastChar %d /Widths [", firstCode, lastCode)
	for c := firstCode; c <= lastCode; c++ {
		if c > firstCode {
			ow.str(" ")
		}
		if g, ok := byCode[c]; ok {
			ow.str(fl(g.width))
		} else {
			ow.str("0")
		}
	}
	ow.printf("] /ToUnicode %d 0 R >>\n", refs.toUnicode)
	endObj()
	return nil
}

// entries renders the resource dictionary entries for one category, using
// the given name prefix.
func (rs *resourceSet) entries(prefix, category string) string {
	var b strings.Builder
	switch category {
	case "Font":
		for i, fr := range rs.fontNums {
			fmt.Fprintf(&b, " /%sF%d %d 0 R", prefix, i+1, fr.font)
		}
	case "XObject":
		for i, num := range rs.imageNums {
			fmt.Fprintf(&b, " /%sI%d %d 0 R", prefix, i+1, num)
		}
		for i, num := range rs.xobjNums {
			fmt.Fprintf(&b, " /%sX%d %d 0 R", prefix, i+1, num)
		}
	case "ExtGState":
		for i, num := range rs.gsNums {
			fmt.Fprintf(&b, " /%sGS%d %d 0 R", prefix, i+1, num)
		}
	case "Shading":
		for i, num := range rs.shadingNums {
			fmt.Fprintf(&b, " /%sSh%d %d 0 R", prefix, i+1, num)
		}
	case "Pattern":
		for i, num := range rs.patternNums {
			fmt.Fprintf(&b, " /%sP%d %d 0 R", prefix, i+1, num)
		}
		for i, num := range rs.shadePatNums {
			fmt.Fprintf(&b, " /%sSP%d %d 0 R", prefix, i+1, num)
		}
	case "ColorSpace":
		for i, num := range rs.spotNums {
			fmt.Fprintf(&b, " /%sCS%d %d 0 R", prefix, i+1, num)
		}
		for i, num := range rs.iccNums {
			fmt.Fprintf(&b, " /%sICC%d %d 0 R", prefix, i+1, num)
		}
		for i, num := range rs.customCSNums {
			fmt.Fprintf(&b, " /%sCCS%d %d 0 R", prefix, i+1, num)
		}
	}
	return b.String()
}

// resourceCategories lists the categories entries knows how to render.
var resourceCategories = []string{"Font", "XObject", "ExtGState", "Shading", "Pattern", "ColorSpace"}

// dictionary renders a complete resource dictionary for content drawn by
// this library, with no source resources to merge in.
func (rs *resourceSet) dictionary(prefix string) string {
	var b strings.Builder
	b.WriteString("/ProcSet [/PDF /Text /ImageB /ImageC]")
	for _, cat := range resourceCategories {
		if e := rs.entries(prefix, cat); e != "" {
			fmt.Fprintf(&b, " /%s <<%s >>", cat, e)
		}
	}
	return b.String()
}

// entryDict renders one category's entries as dictionary values, for
// merging into a resource dictionary that is written as a parsed value
// rather than as text.
func (rs *resourceSet) entryDict(prefix, category string) Dict {
	out := Dict{}
	add := func(name string, num int) { out[Name(prefix+name)] = Ref{Num: num} }
	switch category {
	case "Font":
		for i, fr := range rs.fontNums {
			add(fmt.Sprintf("F%d", i+1), fr.font)
		}
	case "XObject":
		for i, num := range rs.imageNums {
			add(fmt.Sprintf("I%d", i+1), num)
		}
		for i, num := range rs.xobjNums {
			add(fmt.Sprintf("X%d", i+1), num)
		}
	case "ExtGState":
		for i, num := range rs.gsNums {
			add(fmt.Sprintf("GS%d", i+1), num)
		}
	case "Shading":
		for i, num := range rs.shadingNums {
			add(fmt.Sprintf("Sh%d", i+1), num)
		}
	case "Pattern":
		for i, num := range rs.patternNums {
			add(fmt.Sprintf("P%d", i+1), num)
		}
		for i, num := range rs.shadePatNums {
			add(fmt.Sprintf("SP%d", i+1), num)
		}
	case "ColorSpace":
		for i, num := range rs.spotNums {
			add(fmt.Sprintf("CS%d", i+1), num)
		}
		for i, num := range rs.iccNums {
			add(fmt.Sprintf("ICC%d", i+1), num)
		}
		for i, num := range rs.customCSNums {
			add(fmt.Sprintf("CCS%d", i+1), num)
		}
	}
	return out
}
