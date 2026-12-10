package gopdf

import (
	"errors"
	"fmt"
	"io"
	"os"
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
		if img.hasSoftMask() {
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
		bpc := img.bitsPerComp
		if bpc == 0 {
			bpc = 8
			if img.ccitt || img.jbig2 {
				bpc = 1
			}
		}
		var extra string
		if img.colorSpace == "ImageMask" {
			extra = fmt.Sprintf("/Type /XObject /Subtype /Image /ImageMask true /Width %d /Height %d /BitsPerComponent %d ",
				img.width, img.height, bpc)
		} else {
			extra = fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /%s /BitsPerComponent %d ",
				img.width, img.height, img.colorSpace, bpc)
		}
		if img.hasSoftMask() {
			extra += fmt.Sprintf("/SMask %d 0 R ", rs.smaskNums[i])
		} else if maskIdx := img.explicitMaskIndex(len(rs.imageNums)); maskIdx >= 0 {
			extra += fmt.Sprintf("/Mask %d 0 R ", rs.imageNums[maskIdx])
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
		ccittFilter := func() string {
			blackIs1 := "false"
			if img.ccittBlackIs1 {
				blackIs1 = "true"
			}
			return fmt.Sprintf("/Filter /CCITTFaxDecode /DecodeParms << /K -1 /Columns %d /Rows %d /BlackIs1 %s /EndOfBlock true >> ",
				img.width, img.height, blackIs1)
		}
		if img.spoolLen > 0 {
			if d.mediaSpool == nil || d.mediaSpool.file == nil {
				return errors.New("gopdf: media spool closed before writing spooled image")
			}
			switch {
			case img.dct:
				extra += "/Filter /DCTDecode "
			case img.ccitt:
				extra += ccittFilter()
			case img.jbig2:
				extra += "/Filter /JBIG2Decode "
			case img.jpx:
				extra += "/Filter /JPXDecode "
			case img.spoolCompressed:
				extra += "/Filter /FlateDecode "
			}
			if err := writeSpooledStream(ow, extra, d.mediaSpool.file, img.spoolOff, img.spoolLen); err != nil {
				return err
			}
		} else if img.dct || img.ccitt || img.jbig2 || img.jpx {
			// JPEG, CCITT Group 4, JBIG2 and JPEG 2000 streams are pre-encoded
			// and must not be double-compressed (but are still encrypted when
			// encryption is enabled).
			switch {
			case img.dct:
				extra += "/Filter /DCTDecode "
			case img.ccitt:
				extra += ccittFilter()
			case img.jbig2:
				extra += "/Filter /JBIG2Decode "
			default:
				extra += "/Filter /JPXDecode "
			}
			if err := ow.writeStream(extra, img.data, false); err != nil {
				return err
			}
		} else if err := ow.writeStream(extra, img.data, d.Compress); err != nil {
			return err
		}
		endObj()

		if img.hasSoftMask() {
			beginObj(rs.smaskNums[i])
			extra := fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 ",
				img.width, img.height)
			if img.smaskLen > 0 {
				if d.mediaSpool == nil || d.mediaSpool.file == nil {
					return errors.New("gopdf: media spool closed before writing spooled image soft mask")
				}
				if img.smaskCompressed {
					extra += "/Filter /FlateDecode "
				}
				if err := writeSpooledStream(ow, extra, d.mediaSpool.file, img.smaskOff, img.smaskLen); err != nil {
					return err
				}
			} else if err := ow.writeStream(extra, img.smask, d.Compress); err != nil {
				return err
			}
			endObj()
		}
	}

	for i, a := range d.alphas {
		beginObj(rs.gsNums[i])
		ow.printf("<< /Type /ExtGState /ca %s /CA %s", fl(a.fill), fl(a.stroke))
		if a.blend != "" {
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
		var altBuf strings.Builder
		writeName(&altBuf, Name(icc.alternate))
		extra := fmt.Sprintf("/N %d /Alternate %s ", icc.nComponents, altBuf.String())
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

	var subLitCtx writeCtx
	if ctx != nil {
		subLitCtx = *ctx
	}
	subLitCtx.refsAreLiteral = true

	for i, pat := range d.patterns {
		beginObj(rs.patternNums[i])
		paintType := 1
		if pat.uncolored {
			paintType = 2
		}
		var extra strings.Builder
		fmt.Fprintf(&extra, "/Type /Pattern /PatternType 1 /PaintType %d /TilingType 1 /BBox [0 0 %s %s] /XStep %s /YStep %s /Resources ",
			paintType, fl(pat.w), fl(pat.h), fl(pat.w), fl(pat.h))
		patProps := rs.subProps(ctx, pat.mcAFProps, pat.mcAFRefs)
		writeValue(&extra, rs.subResourceDictObj("", pat.maxXObj, i, patProps), &subLitCtx)
		extra.WriteByte(' ')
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
			extra.WriteString("/Resources ")
			xoProps := rs.subProps(ctx, xo.mcAFProps, xo.mcAFRefs)
			writeValue(&extra, rs.subResourceDictObj("", i, xo.maxPattern, xoProps), &subLitCtx)
			extra.WriteByte(' ')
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

// explicitMaskIndex returns the 0-based index into d.images of an explicit
// 1-bit /Mask ImageMask XObject referenced by img (stored in smaskOff as
// index+1 when !img.hasSoftMask()), or -1 if none.
func (img *imageData) explicitMaskIndex(nImages int) int {
	if img == nil || img.hasSoftMask() || img.smaskOff <= 0 {
		return -1
	}
	idx := int(img.smaskOff - 1)
	if idx < 0 || idx >= nImages {
		return -1
	}
	return idx
}

// writeSpooledStream emits a pre-encoded stream object read from the media
// spool file at [off, off+length). For unencrypted documents, bytes are
// streamed directly through io.Copy with zero per-image full-slice allocation.
// For encrypted documents, only this single stream's slice is read, encrypted,
// written, and immediately released for GC.
func writeSpooledStream(ow *offsetWriter, extra string, f *os.File, off, length int64) error {
	ow.wroteStream = true
	sr := io.NewSectionReader(f, off, length)
	if ow.crypt == nil {
		ow.printf("<< %s/Length %d >>\nstream\n", extra, length)
		n, err := io.Copy(ow, sr)
		if err != nil {
			return err
		}
		if n != length {
			return io.ErrUnexpectedEOF
		}
		ow.str("\nendstream\n")
		return ow.err
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(sr, buf); err != nil {
		return err
	}
	enc := ow.encryptBytes(buf, ow.stmMethod())
	ow.printf("<< %s/Length %d >>\nstream\n", extra, len(enc))
	ow.Write(enc)
	ow.str("\nendstream\n")
	return ow.err
}

// subProps builds a /Properties dictionary combining the document's active
// OCG/OCMD layer properties with any marked-content /AF property dicts.
func (rs *resourceSet) subProps(ctx *writeCtx, mcAFProps []mcAFProp, mcAFRefs []rawRef) Dict {
	var props Dict
	if lp := rs.d.layerProperties(); len(lp) > 0 {
		for k, v := range lp {
			if rr, ok := v.(rawRef); ok && ctx.ref(rr) > 0 {
				if props == nil {
					props = Dict{}
				}
				props[k] = rr
			}
		}
	}
	for i, ref := range mcAFRefs {
		if i < len(mcAFProps) && ctx.ref(ref) > 0 {
			if props == nil {
				props = Dict{}
			}
			props[Name(mcAFProps[i].resName)] = ref
		}
	}
	return props
}

// subResourceDictObj builds a self-contained resource Dict for tiling patterns,
// transparency group Form XObjects, and annotation appearance streams.
// maxXObj < 0 includes all Form XObjects; maxXObj >= 0 includes indices < maxXObj.
// maxPattern < 0 includes all tiling patterns; maxPattern >= 0 includes indices < maxPattern.
func (rs *resourceSet) subResourceDictObj(prefix string, maxXObj, maxPattern int, props Dict) Dict {
	res := Dict{
		"ProcSet": Array{Name("PDF"), Name("Text"), Name("ImageB"), Name("ImageC")},
	}
	if fonts := rs.entryDict(prefix, "Font"); len(fonts) > 0 {
		res["Font"] = fonts
	}
	xobjs := Dict{}
	for i, num := range rs.imageNums {
		xobjs[Name(fmt.Sprintf("%sI%d", prefix, i+1))] = Ref{Num: num}
	}
	limitX := len(rs.xobjNums)
	if maxXObj >= 0 && maxXObj < limitX {
		limitX = maxXObj
	}
	for i := 0; i < limitX; i++ {
		xobjs[Name(fmt.Sprintf("%sX%d", prefix, i+1))] = Ref{Num: rs.xobjNums[i]}
	}
	if len(xobjs) > 0 {
		res["XObject"] = xobjs
	}
	for _, cat := range []string{"ExtGState", "Shading", "ColorSpace"} {
		if d := rs.entryDict(prefix, cat); len(d) > 0 {
			res[Name(cat)] = d
		}
	}
	pats := Dict{}
	limitP := len(rs.patternNums)
	if maxPattern >= 0 && maxPattern < limitP {
		limitP = maxPattern
	}
	for i := 0; i < limitP; i++ {
		pats[Name(fmt.Sprintf("%sP%d", prefix, i+1))] = Ref{Num: rs.patternNums[i]}
	}
	for i, num := range rs.shadePatNums {
		pats[Name(fmt.Sprintf("%sSP%d", prefix, i+1))] = Ref{Num: num}
	}
	if len(pats) > 0 {
		res["Pattern"] = pats
	}
	if len(props) > 0 {
		pCopy := make(Dict, len(props))
		for k, v := range props {
			pCopy[k] = v
		}
		res["Properties"] = pCopy
	}
	return res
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
	scaleStr := exactReal(scale, 64)
	beginObj(refs.font)
	ow.str("<< /Type /Font /Subtype /Type3 /Name ")
	writeName(ow, Name(t3.font.name))
	ow.printf(" /FontBBox [0 0 %s %s] /FontMatrix [%s 0 0 %s 0 0]",
		fl(t3.unitsPerEm), fl(t3.unitsPerEm), scaleStr, scaleStr)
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
			if rs.d.images[i].colorSpace == "ImageMask" {
				continue
			}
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
			if rs.d.images[i].colorSpace == "ImageMask" {
				continue
			}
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
