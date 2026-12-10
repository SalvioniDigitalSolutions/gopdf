package gopdf

import "sort"

// Pure-Go OpenType layout table parser (GPOS kerning & GSUB ligatures/contextual
// forms) so modern TrueType/OpenType fonts without legacy 'kern' tables get
// accurate pair kerning and ligature/Arabic positional substitutions.

type gsubLigature struct {
	components []uint16 // remaining glyph IDs after the first glyph
	ligGlyph   uint16
}

type otAnchor struct {
	x, y  int16
	valid bool
}

type otMarkRec struct {
	class  uint16
	anchor otAnchor
}

type gsubSeqLookup struct {
	seqIndex    uint16
	lookupIndex uint16
}

// otCoverage is a view of an OpenType Coverage table (Format 1 glyph list
// or Format 2 glyph ranges) straight over the font's bytes. Nothing is
// copied or expanded: a table referenced from a thousand rules costs a
// thousand small views, not a thousand copies, and a lookup is a binary
// search, as the specification's sorted order allows.
type otCoverage struct {
	tbl    []byte // the table itself, header included
	format uint16
	count  int // glyphs (Format 1) or range records (Format 2)
}

func (c otCoverage) empty() bool { return c.count == 0 }

func (c otCoverage) contains(g uint16) bool { return c.index(g) >= 0 }

// index returns g's coverage index, or -1 when g is not covered.
func (c otCoverage) index(g uint16) int {
	switch c.format {
	case 1:
		lo, hi := 0, c.count
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if v := be16(c.tbl, 4+mid*2); v < g {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < c.count && be16(c.tbl, 4+lo*2) == g {
			return lo
		}
	case 2:
		// The last range starting at or before g is the only one that
		// can hold it.
		lo, hi := 0, c.count
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if be16(c.tbl, 4+mid*6) <= g {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			rec := 4 + (lo-1)*6
			start, end := be16(c.tbl, rec), be16(c.tbl, rec+2)
			if g >= start && g <= end {
				return int(be16(c.tbl, rec+4)) + int(g-start)
			}
		}
	}
	return -1
}

// forEach visits covered (covIdx, gid) pairs in table order while respecting
// an optional parallel-table limit (>=0; <0 means unlimited), b.maxGID
// (without shifting covIdx for subsequent glyphs or ranges), and b.rem.
func (c otCoverage) forEach(limit int, b *otParseBudget, fn func(covIdx int, gid uint16) bool) {
	if limit == 0 {
		return
	}
	maxGID := 0
	if b != nil {
		maxGID = b.maxGID
	}
	switch c.format {
	case 1:
		n := c.count
		if limit >= 0 && n > limit {
			n = limit
		}
		for i := 0; i < n; i++ {
			if !b.take(1) {
				return
			}
			g := be16(c.tbl, 4+i*2)
			if maxGID > 0 && int(g) >= maxGID {
				continue
			}
			if !fn(i, g) {
				return
			}
		}
	case 2:
		for i := 0; i < c.count; i++ {
			if !b.take(1) {
				return
			}
			rec := 4 + i*6
			s, e := int(be16(c.tbl, rec)), int(be16(c.tbl, rec+2))
			baseIdx := int(be16(c.tbl, rec+4))
			if e < s {
				continue
			}
			if maxGID > 0 {
				if s >= maxGID {
					continue
				}
				if e >= maxGID {
					e = maxGID - 1
				}
			}
			if limit >= 0 {
				if baseIdx >= limit {
					continue
				}
				if baseIdx+(e-s) >= limit {
					e = s + (limit - 1 - baseIdx)
				}
			}
			for g := s; g <= e; g++ {
				if !b.take(1) {
					return
				}
				if !fn(baseIdx+(g-s), uint16(g)) {
					return
				}
			}
		}
	}
}

// otClassDef is a view of an OpenType ClassDef table (Format 1 array or
// Format 2 ranges) over the font's bytes, looked up without expansion.
type otClassDef struct {
	tbl    []byte
	format uint16
	start  uint16 // Format 1: the first glyph classed
	count  int    // Format 1: glyphs classed; Format 2: range records
}

func (cd otClassDef) classOf(g uint16) int {
	switch cd.format {
	case 1:
		if g >= cd.start {
			if idx := int(g - cd.start); idx < cd.count {
				return int(be16(cd.tbl, 6+idx*2))
			}
		}
	case 2:
		lo, hi := 0, cd.count
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if be16(cd.tbl, 4+mid*6) <= g {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			rec := 4 + (lo-1)*6
			if g >= be16(cd.tbl, rec) && g <= be16(cd.tbl, rec+2) {
				return int(be16(cd.tbl, rec+4))
			}
		}
	}
	return 0
}

func (cd otClassDef) forEachNonZero(maxClass int, b *otParseBudget, fn func(gid uint16, cls int) bool) {
	maxGID := 0
	if b != nil {
		maxGID = b.maxGID
	}
	switch cd.format {
	case 1:
		for i := 0; i < cd.count; i++ {
			if !b.take(1) {
				return
			}
			cls := int(be16(cd.tbl, 6+i*2))
			if cls <= 0 || (maxClass > 0 && cls >= maxClass) {
				continue
			}
			g := int(cd.start) + i
			if g > 65535 || (maxGID > 0 && g >= maxGID) {
				break
			}
			if !fn(uint16(g), cls) {
				return
			}
		}
	case 2:
		for i := 0; i < cd.count; i++ {
			if !b.take(1) {
				return
			}
			rec := 4 + i*6
			s, e, cls := int(be16(cd.tbl, rec)), int(be16(cd.tbl, rec+2)), int(be16(cd.tbl, rec+4))
			if cls <= 0 || (maxClass > 0 && cls >= maxClass) || e < s {
				continue
			}
			if maxGID > 0 {
				if s >= maxGID {
					continue
				}
				if e >= maxGID {
					e = maxGID - 1
				}
			}
			for g := s; g <= e; g++ {
				if !b.take(1) {
					return
				}
				if !fn(uint16(g), cls) {
					return
				}
			}
		}
	}
}

type gsubContextRule struct {
	backtrack   [][]uint16 // matched backwards from pos-1
	input       [][]uint16 // matched starting at pos (len >= 1)
	lookahead   [][]uint16 // matched starting at pos+len(input)
	backCov     []otCoverage
	inCov       []otCoverage
	laCov       []otCoverage
	actions     []gsubSeqLookup
	classBased  bool // Format 2 class-based context/chaining rule
	cov         otCoverage
	backCD      otClassDef
	inCD        otClassDef
	laCD        otClassDef
	backClasses []int
	inClasses   []int
	laClasses   []int
}

type gposVal struct {
	xPlace, yPlace, xAdv, yAdv int16
	fromMarkLig                bool // true when xPlace/yPlace came from MarkToLigature attachment
}

type gposCursiveRec struct {
	hasEntry bool
	entry    otAnchor
	hasExit  bool
	exit     otAnchor
}

type otMarkAttachSub struct {
	marks   map[uint16]otMarkRec
	anchors map[uint16][]otAnchor
}

type gposMarkLigSub struct {
	marks      map[uint16]otMarkRec
	ligAnchors map[uint16][][]otAnchor // ligGID -> componentIdx -> classIdx -> anchor
}

type gposLookup struct {
	typ         uint16 // 1=Single, 2=Pair, 3=Cursive, 4=MarkBase, 5=MarkLig, 6=MarkMark, 7=Context, 8=ChainContext
	single      map[uint16]gposVal
	pair        map[uint32][2]gposVal // left<<16|right -> [firstVal, secondVal]
	cursive     map[uint16]gposCursiveRec
	markLigSubs []gposMarkLigSub
	context     []gsubContextRule
}

type gsubReverseRule struct {
	backtrack [][]uint16
	lookahead [][]uint16
	backCov   []otCoverage
	laCov     []otCoverage
	subst     map[uint16]uint16
}

type gsubLookup struct {
	typ       uint16 // 1=Single, 2=Multiple, 3=Alternate, 4=Ligature, 5=Context, 6=ChainContext, 8=ReverseChain
	single    map[uint16]uint16
	multiple  map[uint16][]uint16
	alternate map[uint16][]uint16
	ligatures map[uint16][]gsubLigature
	context   []gsubContextRule
	reverse   []gsubReverseRule
}

type otLayout struct {
	// ligatures maps first GID -> list of ligatures (longest match first).
	ligatures map[uint16][]gsubLigature
	// positional maps feature tag ("isol","init","medi","fina") -> GID -> GID.
	positional map[string]map[uint16]uint16
	// lookups holds all parsed GSUB lookups indexed by lookup index for
	// contextual/chaining/multiple/alternate/reverse-chain execution.
	lookups []gsubLookup
	// activeLookups lists feature-enabled GSUB lookup indices (ccmp/calt/liga/rlig/clig/etc.).
	activeLookups []int
	// GPOS MarkToBase (LookupType 4) & MarkToMark (LookupType 6) per-subtable anchor tables.
	markToBaseSubs []otMarkAttachSub
	markToMarkSubs []otMarkAttachSub
	// Full GPOS lookup table (Types 1, 2, 3, 4, 5, 6, 7, 8).
	gposLookups       []gposLookup
	activeGPOSLookups []int
}

// maxOTLayoutEntries bounds cumulative glyph/class expansion across all
// Coverage and ClassDef tables parsed for a single font, preventing a tiny
// crafted GSUB/GPOS table from exploding heap usage.
const maxOTLayoutEntries = 262144

type otParseBudget struct {
	rem    int
	maxGID int
}

func newOTParseBudget(numGlyphs int) *otParseBudget {
	return &otParseBudget{rem: maxOTLayoutEntries, maxGID: numGlyphs}
}

// take spends n entries of the budget and reports whether there were
// enough. A nil budget is unlimited.
func (b *otParseBudget) take(n int) bool {
	if b == nil {
		return true
	}
	if n < 1 {
		n = 1
	}
	if b.rem < n {
		b.rem = 0
		return false
	}
	b.rem -= n
	return true
}

func (f *ttfFont) parseOpenTypeLayout() {
	// Give each layout phase its own budget so large CJK fonts do not starve
	// later GSUB/GPOS features while crafted tables remain strictly bounded.
	f.parseGPOSKerning(newOTParseBudget(f.numGlyphs))
	f.parseGSUB(newOTParseBudget(f.numGlyphs))
	f.parseGPOSMarks(newOTParseBudget(f.numGlyphs))
	f.parseGPOSAllLookups(newOTParseBudget(f.numGlyphs))
}

// parseGPOSKerning collects the PairPos subtables (Format 1 pair sets and
// Format 2 class pairs) of the GPOS 'kern' feature's lookups, as views
// over the table that kerning looks pairs up in. Nothing is expanded, so
// no pair is ever dropped for want of room.
func (f *ttfFont) parseGPOSKerning(b *otParseBudget) {
	gpos := f.tables["GPOS"]
	if len(gpos) < 10 {
		return
	}
	featureListOff := int(be16(gpos, 6))
	lookupListOff := int(be16(gpos, 8))
	if featureListOff <= 0 || lookupListOff <= 0 || featureListOff+2 > len(gpos) || lookupListOff+2 > len(gpos) {
		return
	}
	kernLookups := otFeatureLookups(gpos, featureListOff, map[string]bool{"kern": true}, b)
	if len(kernLookups) == 0 {
		return
	}
	lookupCount := int(be16(gpos, lookupListOff))
	if lookupListOff+2+lookupCount*2 > len(gpos) {
		return
	}
	for _, idx := range kernLookups {
		if !b.take(1) {
			break
		}
		if idx < 0 || idx >= lookupCount {
			continue
		}
		lOff := lookupListOff + int(be16(gpos, lookupListOff+2+idx*2))
		if lOff+6 > len(gpos) {
			continue
		}
		lType := be16(gpos, lOff)
		subCount := int(be16(gpos, lOff+4))
		if lOff+6+subCount*2 > len(gpos) {
			continue
		}
		var lk gposKernLookup
		// A subtable listed twice can never apply the second time (the
		// first listing already did, or did not apply): keeping one copy
		// keeps the work per pair to the subtables the table really has.
		seenSub := make(map[int]bool)
		for s := 0; s < subCount; s++ {
			if !b.take(1) {
				break
			}
			sOff := lOff + int(be16(gpos, lOff+6+s*2))
			actualType := lType
			if lType == 9 && sOff+8 <= len(gpos) && be16(gpos, sOff) == 1 { // ExtensionPos
				actualType = be16(gpos, sOff+2)
				sOff += int(be32(gpos, sOff+4))
			}
			if seenSub[sOff] {
				continue
			}
			seenSub[sOff] = true
			if actualType == 2 {
				if sub, ok := parseGPOSPairKern(gpos, sOff); ok {
					lk = append(lk, sub)
				}
			}
		}
		if len(lk) > 0 {
			f.gposKern = append(f.gposKern, lk)
		}
	}
}

// gposKernLookup is one lookup of the 'kern' feature: its PairPos
// subtables, of which the first that applies to a pair is the one used.
type gposKernLookup []gposPairSub

// gposPairSub is a PairPos subtable read in place.
type gposPairSub struct {
	tbl      []byte // the whole GPOS table
	off      int
	format   uint16
	cov      otCoverage
	recSize  int // Format 1: a PairValueRecord; Format 2: a Class2Record
	xAdv1Off int // where the first glyph's XAdvance sits in a value record
	// Format 1
	pairSets int
	// Format 2
	c1, c2           otClassDef
	c1Count, c2Count int
}

// parseGPOSPairKern reads a PairPos subtable's header and checks that
// every record it promises lies inside the table.
func parseGPOSPairKern(gpos []byte, off int) (gposPairSub, bool) {
	if off < 0 || off+10 > len(gpos) {
		return gposPairSub{}, false
	}
	vf1, vf2 := be16(gpos, off+4), be16(gpos, off+6)
	s := gposPairSub{
		tbl:      gpos,
		off:      off,
		format:   be16(gpos, off),
		cov:      parseOTCoverageTable(gpos, off+int(be16(gpos, off+2))),
		xAdv1Off: gposXAdvanceOffset(vf1),
	}
	if s.xAdv1Off < 0 || s.cov.empty() {
		return gposPairSub{}, false
	}
	v1Size, v2Size := gposValueRecordSize(vf1), gposValueRecordSize(vf2)
	switch s.format {
	case 1:
		s.pairSets = int(be16(gpos, off+8))
		s.recSize = 2 + v1Size + v2Size
		if off+10+s.pairSets*2 > len(gpos) {
			return gposPairSub{}, false
		}
	case 2:
		if off+16 > len(gpos) {
			return gposPairSub{}, false
		}
		s.c1 = parseOTClassDefTable(gpos, off+int(be16(gpos, off+8)))
		s.c2 = parseOTClassDefTable(gpos, off+int(be16(gpos, off+10)))
		s.c1Count, s.c2Count = int(be16(gpos, off+12)), int(be16(gpos, off+14))
		s.recSize = v1Size + v2Size
		if s.c1Count <= 0 || s.c2Count <= 0 || off+16+s.c1Count*s.c2Count*s.recSize > len(gpos) {
			return gposPairSub{}, false
		}
	default:
		return gposPairSub{}, false
	}
	return s, true
}

// adjust returns the first glyph's XAdvance adjustment for a pair, and
// whether the subtable applies to the pair at all.
func (s *gposPairSub) adjust(left, right uint16) (int, bool) {
	ci := s.cov.index(left)
	if ci < 0 {
		return 0, false
	}
	switch s.format {
	case 1:
		if ci >= s.pairSets {
			return 0, false
		}
		ps := s.off + int(be16(s.tbl, s.off+10+ci*2))
		if ps+2 > len(s.tbl) {
			return 0, false
		}
		n := int(be16(s.tbl, ps))
		if ps+2+n*s.recSize > len(s.tbl) {
			return 0, false
		}
		// Pair value records are sorted by their second glyph.
		lo, hi := 0, n
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if be16(s.tbl, ps+2+mid*s.recSize) < right {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < n {
			rec := ps + 2 + lo*s.recSize
			if be16(s.tbl, rec) == right {
				return int(int16(be16(s.tbl, rec+2+s.xAdv1Off))), true
			}
		}
		return 0, false
	case 2:
		// Every glyph of the coverage has a first class (class 0 when the
		// class table leaves it out), and every glyph a second class.
		c1, c2 := s.c1.classOf(left), s.c2.classOf(right)
		if c1 >= s.c1Count || c2 >= s.c2Count {
			return 0, false
		}
		rec := s.off + 16 + (c1*s.c2Count+c2)*s.recSize
		return int(int16(be16(s.tbl, rec+s.xAdv1Off))), true
	}
	return 0, false
}

func gposValueRecordSize(vf uint16) int {
	n := 0
	for b := uint(0); b < 8; b++ {
		if vf&(1<<b) != 0 {
			n += 2
		}
	}
	return n
}

func gposXAdvanceOffset(vf uint16) int {
	if vf&0x0004 == 0 {
		return -1
	}
	off := 0
	if vf&0x0001 != 0 {
		off += 2
	}
	if vf&0x0002 != 0 {
		off += 2
	}
	return off
}

// parseGSUB parses OpenType GSUB LookupType 1 (SingleSubst for isol/init/medi/fina)
// and LookupType 4 (LigatureSubst for liga/rlig).
func (f *ttfFont) parseGSUB(b *otParseBudget) {
	gsub := f.tables["GSUB"]
	if len(gsub) < 10 {
		return
	}
	featureListOff := int(be16(gsub, 6))
	lookupListOff := int(be16(gsub, 8))
	if featureListOff <= 0 || lookupListOff <= 0 || featureListOff+2 > len(gsub) || lookupListOff+2 > len(gsub) {
		return
	}
	lookupCount := int(be16(gsub, lookupListOff))
	if lookupListOff+2+lookupCount*2 > len(gsub) {
		return
	}
	layout := &otLayout{}

	// 1. Ligature features (liga, rlig).
	ligLookups := otFeatureLookups(gsub, featureListOff, map[string]bool{"liga": true, "rlig": true}, b)
	for _, idx := range ligLookups {
		if !b.take(1) {
			break
		}
		if idx < 0 || idx >= lookupCount {
			continue
		}
		lOff := lookupListOff + int(be16(gsub, lookupListOff+2+idx*2))
		if lOff+6 > len(gsub) {
			continue
		}
		lType := be16(gsub, lOff)
		subCount := int(be16(gsub, lOff+4))
		if lOff+6+subCount*2 > len(gsub) {
			continue
		}
		for s := 0; s < subCount; s++ {
			if !b.take(1) {
				break
			}
			sOff := lOff + int(be16(gsub, lOff+6+s*2))
			actualType := lType
			if lType == 7 && sOff+8 <= len(gsub) && be16(gsub, sOff) == 1 { // ExtensionSubst
				actualType = be16(gsub, sOff+2)
				sOff += int(be32(gsub, sOff+4))
			}
			if actualType == 4 && b.rem > 0 {
				parseGSUBLigatureSubtable(gsub, sOff, layout, b)
			}
		}
	}

	// 2. Positional Arabic joining features (isol, init, medi, fina).
	for _, feat := range []string{"isol", "init", "medi", "fina"} {
		if b.rem <= 0 {
			break
		}
		posLookups := otFeatureLookups(gsub, featureListOff, map[string]bool{feat: true}, b)
		for _, idx := range posLookups {
			if !b.take(1) {
				break
			}
			if idx < 0 || idx >= lookupCount {
				continue
			}
			lOff := lookupListOff + int(be16(gsub, lookupListOff+2+idx*2))
			if lOff+6 > len(gsub) {
				continue
			}
			lType := be16(gsub, lOff)
			subCount := int(be16(gsub, lOff+4))
			if lOff+6+subCount*2 > len(gsub) {
				continue
			}
			for s := 0; s < subCount; s++ {
				if !b.take(1) {
					break
				}
				sOff := lOff + int(be16(gsub, lOff+6+s*2))
				actualType := lType
				if lType == 7 && sOff+8 <= len(gsub) && be16(gsub, sOff) == 1 {
					actualType = be16(gsub, sOff+2)
					sOff += int(be32(gsub, sOff+4))
				}
				if actualType == 1 && b.rem > 0 {
					parseGSUBSingleSubtable(gsub, sOff, feat, layout, b)
				}
			}
		}
	}
	if len(layout.ligatures) > 0 || len(layout.positional) > 0 {
		f.layout = layout
	}
	// 3. Parse all GSUB lookups (Types 1/2/3/4/5/6/8) so contextual, chaining,
	// multiple, alternate, and reverse-chaining substitutions can execute.
	f.parseGSUBAllLookups(gsub, featureListOff, lookupListOff, lookupCount, layout, b)
	if len(layout.activeLookups) > 0 {
		f.layout = layout
	}
}

func parseGSUBSingleSubtable(gsub []byte, off int, feat string, layout *otLayout, b *otParseBudget) {
	if off < 0 || off+6 > len(gsub) || (b != nil && b.rem <= 0) {
		return
	}
	format := be16(gsub, off)
	cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
	if cov.empty() {
		return
	}
	if layout.positional == nil {
		layout.positional = make(map[string]map[uint16]uint16)
	}
	m := layout.positional[feat]
	if m == nil {
		m = make(map[uint16]uint16)
		layout.positional[feat] = m
	}
	switch format {
	case 1:
		delta := int16(be16(gsub, off+4))
		cov.forEach(-1, b, func(_ int, g uint16) bool {
			m[g] = uint16(int(g) + int(delta))
			return true
		})
	case 2:
		count := int(be16(gsub, off+4))
		if count == 0 || off+6+count*2 > len(gsub) {
			return
		}
		cov.forEach(count, b, func(i int, g uint16) bool {
			m[g] = be16(gsub, off+6+i*2)
			return true
		})
	}
}

func parseGSUBLigatureSubtable(gsub []byte, off int, layout *otLayout, b *otParseBudget) {
	if off < 0 || off+6 > len(gsub) || be16(gsub, off) != 1 || (b != nil && b.rem <= 0) {
		return
	}
	cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
	setCount := int(be16(gsub, off+4))
	if cov.empty() || setCount == 0 || off+6+setCount*2 > len(gsub) {
		return
	}
	if layout.ligatures == nil {
		layout.ligatures = make(map[uint16][]gsubLigature)
	}
	cov.forEach(setCount, b, func(i int, first uint16) bool {
		lsOff := off + int(be16(gsub, off+6+i*2))
		if lsOff+2 > len(gsub) {
			return true
		}
		ligCount := int(be16(gsub, lsOff))
		if lsOff+2+ligCount*2 > len(gsub) {
			return true
		}
		for j := 0; j < ligCount; j++ {
			if !b.take(1) {
				return false
			}
			lOff := lsOff + int(be16(gsub, lsOff+2+j*2))
			if lOff+4 > len(gsub) {
				continue
			}
			ligGID := be16(gsub, lOff)
			compCount := int(be16(gsub, lOff+2))
			if compCount < 2 || lOff+4+(compCount-1)*2 > len(gsub) {
				continue
			}
			if !b.take(compCount - 1) {
				return false
			}
			comps := make([]uint16, compCount-1)
			for k := 0; k < compCount-1; k++ {
				comps[k] = be16(gsub, lOff+4+k*2)
			}
			layout.ligatures[first] = append(layout.ligatures[first], gsubLigature{
				components: comps,
				ligGlyph:   ligGID,
			})
		}
		return true
	})
}

// otFeatureLookups returns the sorted, deduplicated lookup indices enabled by
// any feature whose 4-byte tag is in tags.
func otFeatureLookups(tbl []byte, featureListOff int, tags map[string]bool, b *otParseBudget) []int {
	count := int(be16(tbl, featureListOff))
	if featureListOff+2+count*6 > len(tbl) {
		return nil
	}
	seen := make(map[int]bool)
	seenOff := make(map[int]bool)
	for i := 0; i < count; i++ {
		if !b.take(1) {
			break
		}
		rec := featureListOff + 2 + i*6
		tag := string(tbl[rec : rec+4])
		if !tags[tag] {
			continue
		}
		fOff := featureListOff + int(be16(tbl, rec+4))
		if seenOff[fOff] {
			continue
		}
		seenOff[fOff] = true
		if fOff+4 > len(tbl) {
			continue
		}
		lCount := int(be16(tbl, fOff+2))
		if fOff+4+lCount*2 > len(tbl) {
			continue
		}
		for j := 0; j < lCount; j++ {
			if !b.take(1) {
				break
			}
			seen[int(be16(tbl, fOff+4+j*2))] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for idx := range seen {
		out = append(out, idx)
	}
	sort.Ints(out)
	return out
}

func parseOTCoverageTable(tbl []byte, off int) otCoverage {
	if off < 0 || off+4 > len(tbl) {
		return otCoverage{}
	}
	format := be16(tbl, off)
	count := int(be16(tbl, off+2))
	rec := 0
	switch format {
	case 1:
		rec = 2
	case 2:
		rec = 6
	default:
		return otCoverage{}
	}
	end := off + 4 + count*rec
	if count == 0 || end > len(tbl) {
		return otCoverage{}
	}
	return otCoverage{tbl: tbl[off:end:end], format: format, count: count}
}

func parseOTClassDefTable(tbl []byte, off int) otClassDef {
	if off < 0 || off+4 > len(tbl) {
		return otClassDef{}
	}
	switch format := be16(tbl, off); format {
	case 1:
		if off+6 > len(tbl) {
			return otClassDef{}
		}
		count := int(be16(tbl, off+4))
		end := off + 6 + count*2
		if count == 0 || end > len(tbl) {
			return otClassDef{}
		}
		return otClassDef{tbl: tbl[off:end:end], format: 1, start: be16(tbl, off+2), count: count}
	case 2:
		count := int(be16(tbl, off+2))
		end := off + 4 + count*6
		if count == 0 || end > len(tbl) {
			return otClassDef{}
		}
		return otClassDef{tbl: tbl[off:end:end], format: 2, count: count}
	}
	return otClassDef{}
}

// applyGSUBLigatures folds consecutive glyph IDs into OpenType GSUB ligatures
// (e.g. f+i -> fi, f+l -> fl, Lam+Alef -> LamAlef) while returning the source
// rune(s) corresponding to each resulting glyph for /ToUnicode and width math.
func (f *ttfFont) applyGSUBLigatures(gids []uint16, runes []rune) ([]uint16, [][]rune) {
	if f.layout == nil || len(f.layout.ligatures) == 0 || len(gids) == 0 {
		outRunes := make([][]rune, len(gids))
		for i, r := range runes {
			outRunes[i] = []rune{r}
		}
		return gids, outRunes
	}
	outG := make([]uint16, 0, len(gids))
	outR := make([][]rune, 0, len(gids))
	for i := 0; i < len(gids); {
		matched := false
		if cands := f.layout.ligatures[gids[i]]; len(cands) > 0 {
			for _, lig := range cands {
				n := len(lig.components)
				if i+n >= len(gids) {
					continue
				}
				ok := true
				for k := 0; k < n; k++ {
					if gids[i+1+k] != lig.components[k] {
						ok = false
						break
					}
				}
				if ok && int(lig.ligGlyph) < f.numGlyphs {
					outG = append(outG, lig.ligGlyph)
					outR = append(outR, append([]rune(nil), runes[i:i+1+n]...))
					i += 1 + n
					matched = true
					break
				}
			}
		}
		if !matched {
			outG = append(outG, gids[i])
			outR = append(outR, []rune{runes[i]})
			i++
		}
	}
	return outG, outR
}

// --- OpenType GPOS MarkToBase (Type 4) & MarkToMark (Type 6) ---

func (f *ttfFont) parseGPOSMarks(b *otParseBudget) {
	gpos := f.tables["GPOS"]
	if len(gpos) < 10 {
		return
	}
	featureListOff := int(be16(gpos, 6))
	lookupListOff := int(be16(gpos, 8))
	if featureListOff <= 0 || lookupListOff <= 0 || featureListOff+2 > len(gpos) || lookupListOff+2 > len(gpos) {
		return
	}
	markLookups := otFeatureLookups(gpos, featureListOff, map[string]bool{
		"mark": true, "mkmk": true, "abvm": true, "blwm": true,
	}, b)
	if len(markLookups) == 0 {
		return
	}
	lookupCount := int(be16(gpos, lookupListOff))
	if lookupListOff+2+lookupCount*2 > len(gpos) {
		return
	}
	layout := f.layout
	if layout == nil {
		layout = &otLayout{}
	}
	for _, idx := range markLookups {
		if !b.take(1) {
			break
		}
		if idx < 0 || idx >= lookupCount {
			continue
		}
		lOff := lookupListOff + int(be16(gpos, lookupListOff+2+idx*2))
		if lOff+6 > len(gpos) {
			continue
		}
		lType := be16(gpos, lOff)
		subCount := int(be16(gpos, lOff+4))
		if lOff+6+subCount*2 > len(gpos) {
			continue
		}
		for s := 0; s < subCount; s++ {
			if !b.take(1) {
				break
			}
			sOff := lOff + int(be16(gpos, lOff+6+s*2))
			actualType := lType
			if lType == 9 && sOff+8 <= len(gpos) && be16(gpos, sOff) == 1 {
				actualType = be16(gpos, sOff+2)
				sOff += int(be32(gpos, sOff+4))
			}
			if actualType == 4 && b.rem > 0 {
				parseGPOSMarkAttachSubtable(gpos, sOff, false, layout, b)
			} else if actualType == 6 && b.rem > 0 {
				parseGPOSMarkAttachSubtable(gpos, sOff, true, layout, b)
			}
		}
	}
	if len(layout.markToBaseSubs) > 0 || len(layout.markToMarkSubs) > 0 {
		f.layout = layout
	}
}

func parseOTAnchor(tbl []byte, off int) (otAnchor, bool) {
	if off < 0 || off+6 > len(tbl) {
		return otAnchor{}, false
	}
	fmtNum := be16(tbl, off)
	if fmtNum < 1 || fmtNum > 3 {
		return otAnchor{}, false
	}
	return otAnchor{x: int16(be16(tbl, off+2)), y: int16(be16(tbl, off+4)), valid: true}, true
}

// parseGPOSMarkAttachSubtable parses LookupType 4 (MarkBasePos) and LookupType 6
// (MarkMarkPos) Format 1 subtables (they share identical binary headers).
func parseGPOSMarkAttachSubtable(gpos []byte, off int, isMarkMark bool, layout *otLayout, b *otParseBudget) {
	if off < 0 || off+12 > len(gpos) || be16(gpos, off) != 1 || (b != nil && b.rem <= 0) {
		return
	}
	markCov := parseOTCoverageTable(gpos, off+int(be16(gpos, off+2)))
	baseCov := parseOTCoverageTable(gpos, off+int(be16(gpos, off+4)))
	classCount := int(be16(gpos, off+6))
	markArrOff := off + int(be16(gpos, off+8))
	baseArrOff := off + int(be16(gpos, off+10))
	if markCov.empty() || baseCov.empty() || classCount <= 0 || classCount > 256 {
		return
	}
	if markArrOff+2 > len(gpos) || baseArrOff+2 > len(gpos) {
		return
	}
	markCount := int(be16(gpos, markArrOff))
	if markCount == 0 || markArrOff+2+markCount*4 > len(gpos) {
		return
	}
	baseCount := int(be16(gpos, baseArrOff))
	if baseCount == 0 || baseArrOff+2+baseCount*classCount*2 > len(gpos) {
		return
	}
	sub := otMarkAttachSub{
		marks:   make(map[uint16]otMarkRec),
		anchors: make(map[uint16][]otAnchor),
	}
	markCov.forEach(markCount, b, func(i int, mg uint16) bool {
		rec := markArrOff + 2 + i*4
		cls := be16(gpos, rec)
		aOff := int(be16(gpos, rec+2))
		if aOff == 0 || int(cls) >= classCount {
			return true
		}
		if anc, ok := parseOTAnchor(gpos, markArrOff+aOff); ok {
			sub.marks[mg] = otMarkRec{class: cls, anchor: anc}
		}
		return true
	})
	baseCov.forEach(baseCount, b, func(i int, bg uint16) bool {
		if classCount > 1 && !b.take(classCount-1) {
			return false
		}
		anchors := make([]otAnchor, classCount)
		any := false
		for c := 0; c < classCount; c++ {
			aOff := int(be16(gpos, baseArrOff+2+(i*classCount+c)*2))
			if aOff == 0 {
				continue
			}
			if anc, ok := parseOTAnchor(gpos, baseArrOff+aOff); ok {
				anchors[c] = anc
				any = true
			}
		}
		if any {
			sub.anchors[bg] = anchors
		}
		return true
	})
	if len(sub.marks) == 0 || len(sub.anchors) == 0 {
		return
	}
	if isMarkMark {
		layout.markToMarkSubs = append(layout.markToMarkSubs, sub)
	} else {
		layout.markToBaseSubs = append(layout.markToBaseSubs, sub)
	}
}

// isMarkGlyph reports whether gid is a combining mark in any GPOS mark
// attachment subtable (MarkToBase, MarkToMark, or MarkToLigature).
func (f *ttfFont) isMarkGlyph(gid uint16) bool {
	if f.layout == nil {
		return false
	}
	for _, sub := range f.layout.markToBaseSubs {
		if _, ok := sub.marks[gid]; ok {
			return true
		}
	}
	for _, sub := range f.layout.markToMarkSubs {
		if _, ok := sub.marks[gid]; ok {
			return true
		}
	}
	for _, lk := range f.layout.gposLookups {
		if lk.typ != 5 {
			continue
		}
		for _, sub := range lk.markLigSubs {
			if _, ok := sub.marks[gid]; ok {
				return true
			}
		}
	}
	return false
}

// hasActiveGPOSPair reports whether (left, right) is already positioned by an
// active GPOS Format 1 PairPos lookup in applyGPOS.
func (f *ttfFont) hasActiveGPOSPair(left, right uint16) bool {
	if f.layout == nil {
		return false
	}
	key := uint32(left)<<16 | uint32(right)
	for _, lIdx := range f.layout.activeGPOSLookups {
		if lIdx < 0 || lIdx >= len(f.layout.gposLookups) {
			continue
		}
		lk := &f.layout.gposLookups[lIdx]
		if lk.typ == 2 {
			if _, ok := lk.pair[key]; ok {
				return true
			}
		}
	}
	return false
}

// markOffset returns the (dx, dy) font-unit displacement to attach markGID onto
// baseGID via GPOS LookupType 4 (MarkToBase).
func (f *ttfFont) markOffset(baseGID, markGID uint16) (dx, dy int16, ok bool) {
	if f.layout == nil || len(f.layout.markToBaseSubs) == 0 {
		return 0, 0, false
	}
	for _, sub := range f.layout.markToBaseSubs {
		mr, hasM := sub.marks[markGID]
		anchors, hasB := sub.anchors[baseGID]
		if !hasM || !hasB || int(mr.class) >= len(anchors) {
			continue
		}
		ba := anchors[mr.class]
		if !ba.valid || !mr.anchor.valid {
			continue
		}
		return ba.x - mr.anchor.x, ba.y - mr.anchor.y, true
	}
	return 0, 0, false
}

// markMarkOffset returns the (dx, dy) font-unit displacement to attach markGID
// onto a preceding mark prevMarkGID via GPOS LookupType 6 (MarkToMark).
func (f *ttfFont) markMarkOffset(prevMarkGID, markGID uint16) (dx, dy int16, ok bool) {
	if f.layout == nil || len(f.layout.markToMarkSubs) == 0 {
		return 0, 0, false
	}
	for _, sub := range f.layout.markToMarkSubs {
		mr, hasM := sub.marks[markGID]
		anchors, hasB := sub.anchors[prevMarkGID]
		if !hasM || !hasB || int(mr.class) >= len(anchors) {
			continue
		}
		ba := anchors[mr.class]
		if !ba.valid || !mr.anchor.valid {
			continue
		}
		return ba.x - mr.anchor.x, ba.y - mr.anchor.y, true
	}
	return 0, 0, false
}

// --- Full OpenType GSUB Lookups (Types 1, 2, 3, 4, 5, 6, 8) ---

func (f *ttfFont) parseGSUBAllLookups(gsub []byte, featureListOff, lookupListOff, lookupCount int, layout *otLayout, b *otParseBudget) {
	if lookupCount <= 0 || lookupCount > 4096 {
		return
	}
	lookups := make([]gsubLookup, lookupCount)
	for idx := 0; idx < lookupCount && b.rem > 0; idx++ {
		if !b.take(1) {
			break
		}
		lOff := lookupListOff + int(be16(gsub, lookupListOff+2+idx*2))
		if lOff+6 > len(gsub) {
			continue
		}
		lType := be16(gsub, lOff)
		subCount := int(be16(gsub, lOff+4))
		if lOff+6+subCount*2 > len(gsub) {
			continue
		}
		lk := &lookups[idx]
		for s := 0; s < subCount && b.rem > 0; s++ {
			if !b.take(1) {
				break
			}
			sOff := lOff + int(be16(gsub, lOff+6+s*2))
			actualType := lType
			if lType == 7 && sOff+8 <= len(gsub) && be16(gsub, sOff) == 1 {
				actualType = be16(gsub, sOff+2)
				sOff += int(be32(gsub, sOff+4))
			}
			lk.typ = actualType
			switch actualType {
			case 1:
				parseGSUBSingleInto(gsub, sOff, lk, b)
			case 2:
				parseGSUBMultipleSubtable(gsub, sOff, lk, b)
			case 3:
				parseGSUBAlternateSubtable(gsub, sOff, lk, b)
			case 4:
				tmp := &otLayout{}
				parseGSUBLigatureSubtable(gsub, sOff, tmp, b)
				if len(tmp.ligatures) > 0 {
					if lk.ligatures == nil {
						lk.ligatures = make(map[uint16][]gsubLigature)
					}
					for k, v := range tmp.ligatures {
						lk.ligatures[k] = append(lk.ligatures[k], v...)
					}
				}
			case 5:
				parseGSUBContextSubtable(gsub, sOff, lk, b)
			case 6:
				parseGSUBChainContextSubtable(gsub, sOff, lk, b)
			case 8:
				parseGSUBReverseChainSubtable(gsub, sOff, lk, b)
			}
		}
	}
	layout.lookups = lookups
	active := otFeatureLookups(gsub, featureListOff, map[string]bool{
		"ccmp": true, "calt": true, "clig": true, "liga": true, "rlig": true,
		"akhn": true, "rphf": true, "half": true, "pres": true, "abvs": true, "blws": true, "psts": true,
	}, b)
	for _, i := range active {
		if i >= 0 && i < lookupCount {
			layout.activeLookups = append(layout.activeLookups, i)
		}
	}
}

func parseGSUBSingleInto(gsub []byte, off int, lk *gsubLookup, b *otParseBudget) {
	if off < 0 || off+6 > len(gsub) || (b != nil && b.rem <= 0) {
		return
	}
	format := be16(gsub, off)
	cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
	if cov.empty() {
		return
	}
	if lk.single == nil {
		lk.single = make(map[uint16]uint16)
	}
	switch format {
	case 1:
		delta := int16(be16(gsub, off+4))
		cov.forEach(-1, b, func(_ int, g uint16) bool {
			lk.single[g] = uint16(int(g) + int(delta))
			return true
		})
	case 2:
		count := int(be16(gsub, off+4))
		if count == 0 || off+6+count*2 > len(gsub) {
			return
		}
		cov.forEach(count, b, func(i int, g uint16) bool {
			lk.single[g] = be16(gsub, off+6+i*2)
			return true
		})
	}
}

func parseGSUBMultipleSubtable(gsub []byte, off int, lk *gsubLookup, b *otParseBudget) {
	if off < 0 || off+6 > len(gsub) || be16(gsub, off) != 1 || (b != nil && b.rem <= 0) {
		return
	}
	cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
	seqCount := int(be16(gsub, off+4))
	if cov.empty() || seqCount == 0 || off+6+seqCount*2 > len(gsub) {
		return
	}
	if lk.multiple == nil {
		lk.multiple = make(map[uint16][]uint16)
	}
	cov.forEach(seqCount, b, func(i int, g uint16) bool {
		sOff := off + int(be16(gsub, off+6+i*2))
		if sOff+2 > len(gsub) {
			return true
		}
		gc := int(be16(gsub, sOff))
		if gc == 0 || sOff+2+gc*2 > len(gsub) {
			return true
		}
		if !b.take(gc) {
			return false
		}
		seq := make([]uint16, gc)
		for j := 0; j < gc; j++ {
			seq[j] = be16(gsub, sOff+2+j*2)
		}
		lk.multiple[g] = seq
		return true
	})
}

func parseGSUBAlternateSubtable(gsub []byte, off int, lk *gsubLookup, b *otParseBudget) {
	if off < 0 || off+6 > len(gsub) || be16(gsub, off) != 1 || (b != nil && b.rem <= 0) {
		return
	}
	cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
	altCount := int(be16(gsub, off+4))
	if cov.empty() || altCount == 0 || off+6+altCount*2 > len(gsub) {
		return
	}
	if lk.alternate == nil {
		lk.alternate = make(map[uint16][]uint16)
	}
	cov.forEach(altCount, b, func(i int, g uint16) bool {
		aOff := off + int(be16(gsub, off+6+i*2))
		if aOff+2 > len(gsub) {
			return true
		}
		gc := int(be16(gsub, aOff))
		if gc == 0 || aOff+2+gc*2 > len(gsub) {
			return true
		}
		if !b.take(gc) {
			return false
		}
		alts := make([]uint16, gc)
		for j := 0; j < gc; j++ {
			alts[j] = be16(gsub, aOff+2+j*2)
		}
		lk.alternate[g] = alts
		return true
	})
}

func parseGSUBContextSubtable(gsub []byte, off int, lk *gsubLookup, b *otParseBudget) {
	if off < 0 || off+6 > len(gsub) || (b != nil && b.rem <= 0) {
		return
	}
	switch be16(gsub, off) {
	case 1: // Simple Glyph Contexts
		cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
		setCount := int(be16(gsub, off+4))
		if cov.empty() || setCount == 0 || off+6+setCount*2 > len(gsub) {
			return
		}
		cov.forEach(setCount, b, func(i int, firstG uint16) bool {
			rsOff := off + int(be16(gsub, off+6+i*2))
			if rsOff+2 > len(gsub) {
				return true
			}
			rc := int(be16(gsub, rsOff))
			if rsOff+2+rc*2 > len(gsub) {
				return true
			}
			for j := 0; j < rc; j++ {
				if !b.take(1) {
					return false
				}
				rOff := rsOff + int(be16(gsub, rsOff+2+j*2))
				if rOff+4 > len(gsub) {
					continue
				}
				glyphCount := int(be16(gsub, rOff))
				substCount := int(be16(gsub, rOff+2))
				if glyphCount < 1 || rOff+4+(glyphCount-1)*2+substCount*4 > len(gsub) {
					continue
				}
				// Rule sets may be shared by many coverage entries: each
				// rule built is paid for, so sharing cannot multiply them.
				if !b.take(glyphCount + substCount) {
					return false
				}
				inp := make([][]uint16, glyphCount)
				inp[0] = []uint16{firstG}
				for k := 1; k < glyphCount; k++ {
					inp[k] = []uint16{be16(gsub, rOff+4+(k-1)*2)}
				}
				actOff := rOff + 4 + (glyphCount-1)*2
				acts := make([]gsubSeqLookup, substCount)
				for k := 0; k < substCount; k++ {
					acts[k] = gsubSeqLookup{
						seqIndex:    be16(gsub, actOff+k*4),
						lookupIndex: be16(gsub, actOff+k*4+2),
					}
				}
				lk.context = append(lk.context, gsubContextRule{input: inp, actions: acts})
			}
			return true
		})
	case 2: // Class-based Contexts (SequenceContextFormat2)
		if off+8 > len(gsub) {
			return
		}
		cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
		inCD := parseOTClassDefTable(gsub, off+int(be16(gsub, off+4)))
		setCount := int(be16(gsub, off+6))
		if off+8+setCount*2 > len(gsub) {
			return
		}
		for cls := 0; cls < setCount; cls++ {
			if !b.take(1) {
				return
			}
			rel := int(be16(gsub, off+8+cls*2))
			if rel == 0 {
				continue
			}
			rsOff := off + rel
			if rsOff+2 > len(gsub) {
				continue
			}
			rc := int(be16(gsub, rsOff))
			if rsOff+2+rc*2 > len(gsub) {
				continue
			}
			for j := 0; j < rc; j++ {
				if !b.take(1) {
					return
				}
				rOff := rsOff + int(be16(gsub, rsOff+2+j*2))
				if rOff+4 > len(gsub) {
					continue
				}
				glyphCount := int(be16(gsub, rOff))
				substCount := int(be16(gsub, rOff+2))
				if glyphCount < 1 || rOff+4+(glyphCount-1)*2+substCount*4 > len(gsub) {
					continue
				}
				if !b.take(glyphCount + substCount) {
					return
				}
				inClasses := make([]int, glyphCount)
				inClasses[0] = cls
				for k := 1; k < glyphCount; k++ {
					inClasses[k] = int(be16(gsub, rOff+4+(k-1)*2))
				}
				actOff := rOff + 4 + (glyphCount-1)*2
				acts := make([]gsubSeqLookup, substCount)
				for k := 0; k < substCount; k++ {
					acts[k] = gsubSeqLookup{
						seqIndex:    be16(gsub, actOff+k*4),
						lookupIndex: be16(gsub, actOff+k*4+2),
					}
				}
				lk.context = append(lk.context, gsubContextRule{
					classBased: true,
					cov:        cov,
					inCD:       inCD,
					inClasses:  inClasses,
					actions:    acts,
				})
			}
		}
	case 3: // Coverage-based Contexts
		glyphCount := int(be16(gsub, off+2))
		substCount := int(be16(gsub, off+4))
		if glyphCount < 1 || off+6+glyphCount*2+substCount*4 > len(gsub) {
			return
		}
		if !b.take(1 + glyphCount + substCount) {
			return
		}
		inCov := make([]otCoverage, glyphCount)
		for k := 0; k < glyphCount; k++ {
			inCov[k] = parseOTCoverageTable(gsub, off+int(be16(gsub, off+6+k*2)))
		}
		actOff := off + 6 + glyphCount*2
		acts := make([]gsubSeqLookup, substCount)
		for k := 0; k < substCount; k++ {
			acts[k] = gsubSeqLookup{
				seqIndex:    be16(gsub, actOff+k*4),
				lookupIndex: be16(gsub, actOff+k*4+2),
			}
		}
		lk.context = append(lk.context, gsubContextRule{inCov: inCov, actions: acts})
	}
}

func parseGSUBChainContextSubtable(gsub []byte, off int, lk *gsubLookup, b *otParseBudget) {
	if off < 0 || off+6 > len(gsub) || (b != nil && b.rem <= 0) {
		return
	}
	switch be16(gsub, off) {
	case 1: // Simple Glyph Chaining Context
		cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
		setCount := int(be16(gsub, off+4))
		if cov.empty() || setCount == 0 || off+6+setCount*2 > len(gsub) {
			return
		}
		cov.forEach(setCount, b, func(i int, firstG uint16) bool {
			rsOff := off + int(be16(gsub, off+6+i*2))
			if rsOff+2 > len(gsub) {
				return true
			}
			rc := int(be16(gsub, rsOff))
			if rsOff+2+rc*2 > len(gsub) {
				return true
			}
			for j := 0; j < rc; j++ {
				if !b.take(1) {
					return false
				}
				p := rsOff + int(be16(gsub, rsOff+2+j*2))
				if p+2 > len(gsub) {
					continue
				}
				backCount := int(be16(gsub, p))
				p += 2
				if p+backCount*2+2 > len(gsub) {
					continue
				}
				if backCount > 0 && !b.take(backCount) {
					return false
				}
				back := make([][]uint16, backCount)
				for k := 0; k < backCount; k++ {
					back[k] = []uint16{be16(gsub, p+k*2)}
				}
				p += backCount * 2
				inCount := int(be16(gsub, p))
				p += 2
				if inCount < 1 || p+(inCount-1)*2+2 > len(gsub) {
					continue
				}
				if !b.take(inCount) {
					return false
				}
				inp := make([][]uint16, inCount)
				inp[0] = []uint16{firstG}
				for k := 1; k < inCount; k++ {
					inp[k] = []uint16{be16(gsub, p+(k-1)*2)}
				}
				p += (inCount - 1) * 2
				laCount := int(be16(gsub, p))
				p += 2
				if p+laCount*2+2 > len(gsub) {
					continue
				}
				if !b.take(laCount) {
					return false
				}
				la := make([][]uint16, laCount)
				for k := 0; k < laCount; k++ {
					la[k] = []uint16{be16(gsub, p+k*2)}
				}
				p += laCount * 2
				subCount := int(be16(gsub, p))
				p += 2
				if p+subCount*4 > len(gsub) {
					continue
				}
				if !b.take(subCount) {
					return false
				}
				acts := make([]gsubSeqLookup, subCount)
				for k := 0; k < subCount; k++ {
					acts[k] = gsubSeqLookup{seqIndex: be16(gsub, p+k*4), lookupIndex: be16(gsub, p+k*4+2)}
				}
				lk.context = append(lk.context, gsubContextRule{backtrack: back, input: inp, lookahead: la, actions: acts})
			}
			return true
		})
	case 2: // Class-based Chaining Context (ChainedSequenceContextFormat2)
		if off+12 > len(gsub) {
			return
		}
		cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
		backCD := parseOTClassDefTable(gsub, off+int(be16(gsub, off+4)))
		inCD := parseOTClassDefTable(gsub, off+int(be16(gsub, off+6)))
		laCD := parseOTClassDefTable(gsub, off+int(be16(gsub, off+8)))
		setCount := int(be16(gsub, off+10))
		if off+12+setCount*2 > len(gsub) {
			return
		}
		for cls := 0; cls < setCount; cls++ {
			if !b.take(1) {
				return
			}
			rel := int(be16(gsub, off+12+cls*2))
			if rel == 0 {
				continue
			}
			rsOff := off + rel
			if rsOff+2 > len(gsub) {
				continue
			}
			rc := int(be16(gsub, rsOff))
			if rsOff+2+rc*2 > len(gsub) {
				continue
			}
			for j := 0; j < rc; j++ {
				if !b.take(1) {
					return
				}
				p := rsOff + int(be16(gsub, rsOff+2+j*2))
				if p+2 > len(gsub) {
					continue
				}
				backCount := int(be16(gsub, p))
				p += 2
				if p+backCount*2+2 > len(gsub) {
					continue
				}
				if backCount > 0 && !b.take(backCount) {
					return
				}
				backClasses := make([]int, backCount)
				for k := 0; k < backCount; k++ {
					backClasses[k] = int(be16(gsub, p+k*2))
				}
				p += backCount * 2
				inCount := int(be16(gsub, p))
				p += 2
				if inCount < 1 || p+(inCount-1)*2+2 > len(gsub) {
					continue
				}
				if !b.take(inCount) {
					return
				}
				inClasses := make([]int, inCount)
				inClasses[0] = cls
				for k := 1; k < inCount; k++ {
					inClasses[k] = int(be16(gsub, p+(k-1)*2))
				}
				p += (inCount - 1) * 2
				laCount := int(be16(gsub, p))
				p += 2
				if p+laCount*2+2 > len(gsub) {
					continue
				}
				if !b.take(laCount) {
					return
				}
				laClasses := make([]int, laCount)
				for k := 0; k < laCount; k++ {
					laClasses[k] = int(be16(gsub, p+k*2))
				}
				p += laCount * 2
				subCount := int(be16(gsub, p))
				p += 2
				if p+subCount*4 > len(gsub) {
					continue
				}
				if !b.take(subCount) {
					return
				}
				acts := make([]gsubSeqLookup, subCount)
				for k := 0; k < subCount; k++ {
					acts[k] = gsubSeqLookup{seqIndex: be16(gsub, p+k*4), lookupIndex: be16(gsub, p+k*4+2)}
				}
				lk.context = append(lk.context, gsubContextRule{
					classBased:  true,
					cov:         cov,
					backCD:      backCD,
					inCD:        inCD,
					laCD:        laCD,
					backClasses: backClasses,
					inClasses:   inClasses,
					laClasses:   laClasses,
					actions:     acts,
				})
			}
		}
	case 3: // Coverage-based Chaining Context
		p := off + 2
		backCount := int(be16(gsub, p))
		p += 2
		if p+backCount*2+2 > len(gsub) {
			return
		}
		if !b.take(1 + backCount) {
			return
		}
		backCov := make([]otCoverage, backCount)
		for k := 0; k < backCount; k++ {
			backCov[k] = parseOTCoverageTable(gsub, off+int(be16(gsub, p+k*2)))
		}
		p += backCount * 2
		inCount := int(be16(gsub, p))
		p += 2
		if inCount < 1 || p+inCount*2+2 > len(gsub) {
			return
		}
		if !b.take(inCount) {
			return
		}
		inCov := make([]otCoverage, inCount)
		for k := 0; k < inCount; k++ {
			inCov[k] = parseOTCoverageTable(gsub, off+int(be16(gsub, p+k*2)))
		}
		p += inCount * 2
		laCount := int(be16(gsub, p))
		p += 2
		if p+laCount*2+2 > len(gsub) {
			return
		}
		if !b.take(laCount) {
			return
		}
		laCov := make([]otCoverage, laCount)
		for k := 0; k < laCount; k++ {
			laCov[k] = parseOTCoverageTable(gsub, off+int(be16(gsub, p+k*2)))
		}
		p += laCount * 2
		subCount := int(be16(gsub, p))
		p += 2
		if p+subCount*4 > len(gsub) {
			return
		}
		if !b.take(subCount) {
			return
		}
		acts := make([]gsubSeqLookup, subCount)
		for k := 0; k < subCount; k++ {
			acts[k] = gsubSeqLookup{seqIndex: be16(gsub, p+k*4), lookupIndex: be16(gsub, p+k*4+2)}
		}
		lk.context = append(lk.context, gsubContextRule{backCov: backCov, inCov: inCov, laCov: laCov, actions: acts})
	}
}

func parseGSUBReverseChainSubtable(gsub []byte, off int, lk *gsubLookup, b *otParseBudget) {
	if off < 0 || off+8 > len(gsub) || be16(gsub, off) != 1 || (b != nil && b.rem <= 0) {
		return
	}
	cov := parseOTCoverageTable(gsub, off+int(be16(gsub, off+2)))
	if cov.empty() {
		return
	}
	p := off + 4
	backCount := int(be16(gsub, p))
	p += 2
	if p+backCount*2+2 > len(gsub) {
		return
	}
	if !b.take(1 + backCount) {
		return
	}
	backCov := make([]otCoverage, backCount)
	for k := 0; k < backCount; k++ {
		backCov[k] = parseOTCoverageTable(gsub, off+int(be16(gsub, p+k*2)))
	}
	p += backCount * 2
	laCount := int(be16(gsub, p))
	p += 2
	if p+laCount*2+2 > len(gsub) {
		return
	}
	if laCount > 0 && !b.take(laCount) {
		return
	}
	laCov := make([]otCoverage, laCount)
	for k := 0; k < laCount; k++ {
		laCov[k] = parseOTCoverageTable(gsub, off+int(be16(gsub, p+k*2)))
	}
	p += laCount * 2
	subCount := int(be16(gsub, p))
	p += 2
	if subCount == 0 || p+subCount*2 > len(gsub) {
		return
	}
	var subst map[uint16]uint16
	cov.forEach(subCount, b, func(i int, g uint16) bool {
		if subst == nil {
			subst = make(map[uint16]uint16)
		}
		subst[g] = be16(gsub, p+i*2)
		return true
	})
	if len(subst) > 0 {
		lk.reverse = append(lk.reverse, gsubReverseRule{backCov: backCov, laCov: laCov, subst: subst})
	}
}

func glyphInSet(g uint16, set []uint16) bool {
	for _, s := range set {
		if s == g {
			return true
		}
	}
	return false
}

// applyGSUB executes active GSUB lookups (Single, Multiple, Ligature, Context,
// ChainContext, ReverseChain) over gids, preserving source rune attribution.
func (f *ttfFont) applyGSUB(gids []uint16, runes []rune) ([]uint16, [][]rune) {
	if f.layout == nil || len(gids) == 0 {
		return f.applyGSUBLigatures(gids, runes)
	}
	if len(f.layout.activeLookups) == 0 {
		return f.applyGSUBLigatures(gids, runes)
	}
	curG := append([]uint16(nil), gids...)
	curR := make([][]rune, len(gids))
	for i, r := range runes {
		curR[i] = []rune{r}
	}
	maxLen := len(gids)*4 + 64
	if maxLen > 65536 {
		maxLen = 65536
	}
	if len(gids) > maxLen {
		maxLen = len(gids)
	}
	rules := 0
	for i := range f.layout.lookups {
		rules += len(f.layout.lookups[i].context) + len(f.layout.lookups[i].reverse)
	}
	work := otApplyBudget(maxLen, len(f.layout.lookups), rules)
	for _, lIdx := range f.layout.activeLookups {
		if lIdx < 0 || lIdx >= len(f.layout.lookups) {
			continue
		}
		curG, curR = f.execGSUBLookup(lIdx, curG, curR, 0, maxLen, &work)
	}
	return curG, curR
}

// otApplyBudget sizes the work a GSUB or GPOS pass over n glyphs may do
// to the text and the font: every lookup visiting every glyph and
// trying every rule there, twice over, which leaves room for nested
// lookups to run as well. Nested lookups called by context rules are
// paid from it, so rules that call each other cannot multiply the work
// beyond what the input sizes allow.
func otApplyBudget(n, lookups, rules int) int {
	return (n+1)*(lookups+rules+1)*2 + 8192
}

func contextRuleMatchLen(rule gsubContextRule) int {
	matchLen := len(rule.input)
	if len(rule.inCov) > 0 {
		matchLen = len(rule.inCov)
	}
	if rule.classBased {
		matchLen = len(rule.inClasses)
	}
	if matchLen < 1 {
		matchLen = 1
	}
	return matchLen
}

func (f *ttfFont) execGSUBLookup(lIdx int, gids []uint16, rGroups [][]rune, depth, maxLen int, work *int) ([]uint16, [][]rune) {
	if depth > 4 || *work <= 0 || lIdx < 0 || lIdx >= len(f.layout.lookups) || len(gids) == 0 {
		return gids, rGroups
	}
	*work -= 1 + len(gids)
	lk := &f.layout.lookups[lIdx]
	switch lk.typ {
	case 1: // SingleSubst
		outG := append([]uint16(nil), gids...)
		for i, g := range outG {
			if sub, ok := lk.single[g]; ok && int(sub) < f.numGlyphs {
				outG[i] = sub
			}
		}
		return outG, rGroups
	case 2: // MultipleSubst
		outG := make([]uint16, 0, len(gids))
		outR := make([][]rune, 0, len(gids))
		for i, g := range gids {
			if seq, ok := lk.multiple[g]; ok && len(seq) > 0 {
				valid := len(outG)+len(seq)+(len(gids)-1-i) <= maxLen
				if valid {
					for _, sg := range seq {
						if int(sg) >= f.numGlyphs {
							valid = false
							break
						}
					}
				}
				if valid {
					for j, sg := range seq {
						outG = append(outG, sg)
						if j == 0 {
							outR = append(outR, rGroups[i])
						} else {
							outR = append(outR, nil)
						}
					}
					continue
				}
			}
			outG = append(outG, g)
			outR = append(outR, rGroups[i])
		}
		return outG, outR
	case 3: // AlternateSubst (pick first alternate if requested via contextual action)
		outG := append([]uint16(nil), gids...)
		for i, g := range outG {
			if alts, ok := lk.alternate[g]; ok && len(alts) > 0 && int(alts[0]) < f.numGlyphs {
				outG[i] = alts[0]
			}
		}
		return outG, rGroups
	case 4: // LigatureSubst
		outG := make([]uint16, 0, len(gids))
		outR := make([][]rune, 0, len(gids))
		for i := 0; i < len(gids); {
			matched := false
			for _, lig := range lk.ligatures[gids[i]] {
				n := len(lig.components)
				if i+n >= len(gids) || int(lig.ligGlyph) >= f.numGlyphs {
					continue
				}
				ok := true
				for k := 0; k < n; k++ {
					if gids[i+1+k] != lig.components[k] {
						ok = false
						break
					}
				}
				if ok {
					outG = append(outG, lig.ligGlyph)
					var merged []rune
					for k := 0; k <= n; k++ {
						merged = append(merged, rGroups[i+k]...)
					}
					outR = append(outR, merged)
					i += 1 + n
					matched = true
					break
				}
			}
			if !matched {
				outG = append(outG, gids[i])
				outR = append(outR, rGroups[i])
				i++
			}
		}
		return outG, outR
	case 5, 6: // ContextSubst & ChainContextSubst
		curG := append([]uint16(nil), gids...)
		curR := append([][]rune(nil), rGroups...)
		for pos := 0; pos < len(curG); {
			advanced := false
			for _, rule := range lk.context {
				if *work <= 0 {
					return curG, curR
				}
				*work--
				if !matchContextRule(curG, pos, rule) {
					continue
				}
				matchLen := contextRuleMatchLen(rule)
				delta := 0
				for _, act := range rule.actions {
					target := pos + int(act.seqIndex) + delta
					if target < pos || target >= len(curG) {
						continue
					}
					subEnd := target + 1
					if int(act.lookupIndex) < len(f.layout.lookups) && f.layout.lookups[act.lookupIndex].typ == 4 {
						spanEnd := pos + matchLen + delta
						if spanEnd > len(curG) {
							spanEnd = len(curG)
						}
						if spanEnd > subEnd {
							subEnd = spanEnd
						}
					}
					origSpan := subEnd - target
					subCap := maxLen - (len(curG) - origSpan)
					if subCap < origSpan {
						subCap = origSpan
					}
					subG, subR := f.execGSUBLookup(int(act.lookupIndex), curG[target:subEnd], curR[target:subEnd], depth+1, subCap, work)
					if len(curG)-origSpan+len(subG) > maxLen {
						break
					}
					nextG := make([]uint16, 0, len(curG)-origSpan+len(subG))
					nextG = append(nextG, curG[:target]...)
					nextG = append(nextG, subG...)
					nextG = append(nextG, curG[subEnd:]...)
					curG = nextG
					nextR := make([][]rune, 0, len(curR)-origSpan+len(subR))
					nextR = append(nextR, curR[:target]...)
					nextR = append(nextR, subR...)
					nextR = append(nextR, curR[subEnd:]...)
					curR = nextR
					delta += len(subG) - origSpan
				}
				step := matchLen + delta
				if step < 1 {
					step = 1
				}
				pos += step
				advanced = true
				break
			}
			if !advanced {
				pos++
			}
		}
		return curG, curR
	case 8: // ReverseChainSingleSubst (right-to-left)
		outG := append([]uint16(nil), gids...)
		for pos := len(outG) - 1; pos >= 0; pos-- {
			for _, rule := range lk.reverse {
				if *work <= 0 {
					return outG, rGroups
				}
				*work--
				sub, ok := rule.subst[outG[pos]]
				if !ok || int(sub) >= f.numGlyphs {
					continue
				}
				if matchReverseRule(outG, pos, rule) {
					outG[pos] = sub
					break
				}
			}
		}
		return outG, rGroups
	}
	return gids, rGroups
}

func matchContextRule(gids []uint16, pos int, rule gsubContextRule) bool {
	if rule.classBased {
		if pos < len(rule.backClasses) || pos+len(rule.inClasses)+len(rule.laClasses) > len(gids) {
			return false
		}
		if !rule.cov.empty() && !rule.cov.contains(gids[pos]) {
			return false
		}
		for k, want := range rule.backClasses {
			if rule.backCD.classOf(gids[pos-1-k]) != want {
				return false
			}
		}
		for k, want := range rule.inClasses {
			if rule.inCD.classOf(gids[pos+k]) != want {
				return false
			}
		}
		baseLA := pos + len(rule.inClasses)
		for k, want := range rule.laClasses {
			if rule.laCD.classOf(gids[baseLA+k]) != want {
				return false
			}
		}
		return true
	}
	if len(rule.inCov) > 0 {
		if pos < len(rule.backCov) || pos+len(rule.inCov)+len(rule.laCov) > len(gids) {
			return false
		}
		for k, cov := range rule.backCov {
			if !cov.contains(gids[pos-1-k]) {
				return false
			}
		}
		for k, cov := range rule.inCov {
			if !cov.contains(gids[pos+k]) {
				return false
			}
		}
		baseLA := pos + len(rule.inCov)
		for k, cov := range rule.laCov {
			if !cov.contains(gids[baseLA+k]) {
				return false
			}
		}
		return true
	}
	if pos < len(rule.backtrack) || pos+len(rule.input)+len(rule.lookahead) > len(gids) {
		return false
	}
	for k, set := range rule.backtrack {
		if !glyphInSet(gids[pos-1-k], set) {
			return false
		}
	}
	for k, set := range rule.input {
		if !glyphInSet(gids[pos+k], set) {
			return false
		}
	}
	baseLA := pos + len(rule.input)
	for k, set := range rule.lookahead {
		if !glyphInSet(gids[baseLA+k], set) {
			return false
		}
	}
	return true
}

func matchReverseRule(gids []uint16, pos int, rule gsubReverseRule) bool {
	if len(rule.backCov) > 0 || len(rule.laCov) > 0 {
		if pos < len(rule.backCov) || pos+1+len(rule.laCov) > len(gids) {
			return false
		}
		for k, cov := range rule.backCov {
			if !cov.contains(gids[pos-1-k]) {
				return false
			}
		}
		for k, cov := range rule.laCov {
			if !cov.contains(gids[pos+1+k]) {
				return false
			}
		}
		return true
	}
	if pos < len(rule.backtrack) || pos+1+len(rule.lookahead) > len(gids) {
		return false
	}
	for k, set := range rule.backtrack {
		if !glyphInSet(gids[pos-1-k], set) {
			return false
		}
	}
	for k, set := range rule.lookahead {
		if !glyphInSet(gids[pos+1+k], set) {
			return false
		}
	}
	return true
}

// --- Full OpenType GPOS Lookups (Types 1, 2, 3, 5, 7, 8, 9) ---

func parseGPOSValueRecord(tbl []byte, off int, valFmt uint16) (gposVal, int) {
	var v gposVal
	p := off
	if valFmt&0x0001 != 0 && p+2 <= len(tbl) {
		v.xPlace = int16(be16(tbl, p))
		p += 2
	}
	if valFmt&0x0002 != 0 && p+2 <= len(tbl) {
		v.yPlace = int16(be16(tbl, p))
		p += 2
	}
	if valFmt&0x0004 != 0 && p+2 <= len(tbl) {
		v.xAdv = int16(be16(tbl, p))
		p += 2
	}
	if valFmt&0x0008 != 0 && p+2 <= len(tbl) {
		v.yAdv = int16(be16(tbl, p))
		p += 2
	}
	// Skip Device/VariationIndex offset fields (bits 4..7).
	for bit := uint16(0x0010); bit <= 0x0080; bit <<= 1 {
		if valFmt&bit != 0 {
			p += 2
		}
	}
	return v, p - off
}

func (f *ttfFont) parseGPOSAllLookups(b *otParseBudget) {
	gpos := f.tables["GPOS"]
	if len(gpos) < 10 {
		return
	}
	featureListOff := int(be16(gpos, 6))
	lookupListOff := int(be16(gpos, 8))
	if featureListOff <= 0 || lookupListOff <= 0 || featureListOff+2 > len(gpos) || lookupListOff+2 > len(gpos) {
		return
	}
	lookupCount := int(be16(gpos, lookupListOff))
	if lookupCount <= 0 || lookupCount > 4096 || lookupListOff+2+lookupCount*2 > len(gpos) {
		return
	}
	lookups := make([]gposLookup, lookupCount)
	anyParsed := false
	for idx := 0; idx < lookupCount && b.rem > 0; idx++ {
		if !b.take(1) {
			break
		}
		lOff := lookupListOff + int(be16(gpos, lookupListOff+2+idx*2))
		if lOff+6 > len(gpos) {
			continue
		}
		lType := be16(gpos, lOff)
		subCount := int(be16(gpos, lOff+4))
		if lOff+6+subCount*2 > len(gpos) {
			continue
		}
		lk := &lookups[idx]
		for s := 0; s < subCount && b.rem > 0; s++ {
			if !b.take(1) {
				break
			}
			sOff := lOff + int(be16(gpos, lOff+6+s*2))
			actualType := lType
			if lType == 9 && sOff+8 <= len(gpos) && be16(gpos, sOff) == 1 {
				actualType = be16(gpos, sOff+2)
				sOff += int(be32(gpos, sOff+4))
			}
			lk.typ = actualType
			switch actualType {
			case 1: // SinglePos
				parseGPOSSingleSubtable(gpos, sOff, lk, b)
				anyParsed = true
			case 2: // PairPos (also available for contextual GPOS invocation)
				parseGPOSPairInto(gpos, sOff, lk, b)
				anyParsed = true
			case 3: // CursivePos
				parseGPOSCursiveSubtable(gpos, sOff, lk, b)
				anyParsed = true
			case 5: // MarkToLigature
				parseGPOSMarkLigSubtable(gpos, sOff, lk, b)
				anyParsed = true
			case 7: // ContextPos (identical binary format to GSUB LookupType 5)
				var tmp gsubLookup
				parseGSUBContextSubtable(gpos, sOff, &tmp, b)
				lk.context = append(lk.context, tmp.context...)
				anyParsed = true
			case 8: // ChainContextPos (identical binary format to GSUB LookupType 6)
				var tmp gsubLookup
				parseGSUBChainContextSubtable(gpos, sOff, &tmp, b)
				lk.context = append(lk.context, tmp.context...)
				anyParsed = true
			}
		}
	}
	if !anyParsed {
		return
	}
	if f.layout == nil {
		f.layout = &otLayout{}
	}
	f.layout.gposLookups = lookups
	active := otFeatureLookups(gpos, featureListOff, map[string]bool{
		"kern": true, "mark": true, "mkmk": true, "curs": true,
		"dist": true, "abvm": true, "blwm": true, "palt": true, "cpsp": true,
	}, b)
	for _, i := range active {
		if i >= 0 && i < lookupCount {
			f.layout.activeGPOSLookups = append(f.layout.activeGPOSLookups, i)
		}
	}
}

func parseGPOSSingleSubtable(gpos []byte, off int, lk *gposLookup, b *otParseBudget) {
	if off < 0 || off+6 > len(gpos) || (b != nil && b.rem <= 0) {
		return
	}
	fmtNum := be16(gpos, off)
	cov := parseOTCoverageTable(gpos, off+int(be16(gpos, off+2)))
	valFmt := be16(gpos, off+4)
	if cov.empty() {
		return
	}
	if lk.single == nil {
		lk.single = make(map[uint16]gposVal)
	}
	switch fmtNum {
	case 1:
		v, _ := parseGPOSValueRecord(gpos, off+6, valFmt)
		cov.forEach(-1, b, func(_ int, g uint16) bool {
			lk.single[g] = v
			return true
		})
	case 2:
		if off+8 > len(gpos) {
			return
		}
		cnt := int(be16(gpos, off+6))
		valSize := gposValueRecordSize(valFmt)
		if cnt == 0 || off+8+cnt*valSize > len(gpos) {
			return
		}
		cov.forEach(cnt, b, func(i int, g uint16) bool {
			v, _ := parseGPOSValueRecord(gpos, off+8+i*valSize, valFmt)
			lk.single[g] = v
			return true
		})
	}
}

func parseGPOSPairInto(gpos []byte, off int, lk *gposLookup, b *otParseBudget) {
	if off < 0 || off+10 > len(gpos) || (b != nil && b.rem <= 0) {
		return
	}
	fmtNum := be16(gpos, off)
	cov := parseOTCoverageTable(gpos, off+int(be16(gpos, off+2)))
	vf1 := be16(gpos, off+4)
	vf2 := be16(gpos, off+6)
	if cov.empty() {
		return
	}
	if lk.pair == nil {
		lk.pair = make(map[uint32][2]gposVal)
	}
	if fmtNum == 1 {
		setCount := int(be16(gpos, off+8))
		if setCount == 0 || off+10+setCount*2 > len(gpos) {
			return
		}
		cov.forEach(setCount, b, func(i int, g1 uint16) bool {
			psOff := off + int(be16(gpos, off+10+i*2))
			if psOff+2 > len(gpos) {
				return true
			}
			pc := int(be16(gpos, psOff))
			p := psOff + 2
			for j := 0; j < pc && p+2 <= len(gpos); j++ {
				if !b.take(1) {
					return false
				}
				g2 := be16(gpos, p)
				p += 2
				v1, s1 := parseGPOSValueRecord(gpos, p, vf1)
				p += s1
				v2, s2 := parseGPOSValueRecord(gpos, p, vf2)
				p += s2
				lk.pair[uint32(g1)<<16|uint32(g2)] = [2]gposVal{v1, v2}
			}
			return true
		})
	}
}

func parseGPOSCursiveSubtable(gpos []byte, off int, lk *gposLookup, b *otParseBudget) {
	if off < 0 || off+6 > len(gpos) || be16(gpos, off) != 1 || (b != nil && b.rem <= 0) {
		return
	}
	cov := parseOTCoverageTable(gpos, off+int(be16(gpos, off+2)))
	cnt := int(be16(gpos, off+4))
	if cov.empty() || cnt == 0 || off+6+cnt*4 > len(gpos) {
		return
	}
	if lk.cursive == nil {
		lk.cursive = make(map[uint16]gposCursiveRec)
	}
	cov.forEach(cnt, b, func(i int, g uint16) bool {
		eOff := int(be16(gpos, off+6+i*4))
		xOff := int(be16(gpos, off+6+i*4+2))
		var rec gposCursiveRec
		if eOff != 0 {
			if a, ok := parseOTAnchor(gpos, off+eOff); ok {
				rec.hasEntry, rec.entry = true, a
			}
		}
		if xOff != 0 {
			if a, ok := parseOTAnchor(gpos, off+xOff); ok {
				rec.hasExit, rec.exit = true, a
			}
		}
		if rec.hasEntry || rec.hasExit {
			lk.cursive[g] = rec
		}
		return true
	})
}

func parseGPOSMarkLigSubtable(gpos []byte, off int, lk *gposLookup, b *otParseBudget) {
	if off < 0 || off+12 > len(gpos) || be16(gpos, off) != 1 || (b != nil && b.rem <= 0) {
		return
	}
	markCov := parseOTCoverageTable(gpos, off+int(be16(gpos, off+2)))
	ligCov := parseOTCoverageTable(gpos, off+int(be16(gpos, off+4)))
	classCount := int(be16(gpos, off+6))
	markArrOff := off + int(be16(gpos, off+8))
	ligArrOff := off + int(be16(gpos, off+10))
	if markCov.empty() || ligCov.empty() || classCount <= 0 || markArrOff+2 > len(gpos) || ligArrOff+2 > len(gpos) {
		return
	}
	markCount := int(be16(gpos, markArrOff))
	ligCount := int(be16(gpos, ligArrOff))
	if markCount == 0 || ligCount == 0 || markArrOff+2+markCount*4 > len(gpos) || ligArrOff+2+ligCount*2 > len(gpos) {
		return
	}
	sub := gposMarkLigSub{
		marks:      make(map[uint16]otMarkRec),
		ligAnchors: make(map[uint16][][]otAnchor),
	}
	markCov.forEach(markCount, b, func(i int, mg uint16) bool {
		cls := be16(gpos, markArrOff+2+i*4)
		aOff := int(be16(gpos, markArrOff+2+i*4+2))
		if aOff != 0 && int(cls) < classCount {
			if anc, ok := parseOTAnchor(gpos, markArrOff+aOff); ok {
				sub.marks[mg] = otMarkRec{class: cls, anchor: anc}
			}
		}
		return true
	})
	ligCov.forEach(ligCount, b, func(i int, lg uint16) bool {
		laOff := ligArrOff + int(be16(gpos, ligArrOff+2+i*2))
		if laOff+2 > len(gpos) {
			return true
		}
		compCount := int(be16(gpos, laOff))
		if compCount == 0 || laOff+2+compCount*classCount*2 > len(gpos) {
			return true
		}
		if !b.take(compCount * classCount) {
			return false
		}
		comps := make([][]otAnchor, compCount)
		for comp := 0; comp < compCount; comp++ {
			row := make([]otAnchor, classCount)
			for c := 0; c < classCount; c++ {
				aOff := int(be16(gpos, laOff+2+(comp*classCount+c)*2))
				if aOff != 0 {
					if anc, ok := parseOTAnchor(gpos, laOff+aOff); ok {
						row[c] = anc
					}
				}
			}
			comps[comp] = row
		}
		sub.ligAnchors[lg] = comps
		return true
	})
	if len(sub.marks) > 0 && len(sub.ligAnchors) > 0 {
		lk.markLigSubs = append(lk.markLigSubs, sub)
	}
}

// applyGPOS evaluates active OpenType GPOS lookups (SinglePos, CursivePos,
// MarkToLigature, ContextPos, ChainContextPos) over gids, returning per-glyph
// font-unit adjustments.
func (f *ttfFont) applyGPOS(gids []uint16) []gposVal {
	out := make([]gposVal, len(gids))
	if f.layout == nil || len(f.layout.activeGPOSLookups) == 0 || len(gids) == 0 {
		return out
	}
	rules := 0
	for i := range f.layout.gposLookups {
		rules += len(f.layout.gposLookups[i].context)
	}
	budget := otApplyBudget(len(gids), len(f.layout.gposLookups), rules)
	for _, lIdx := range f.layout.activeGPOSLookups {
		if budget <= 0 {
			break
		}
		f.execGPOSLookup(lIdx, gids, out, 0, &budget)
	}
	return out
}

func (f *ttfFont) applyGPOSCursiveAt(lk *gposLookup, gids []uint16, out []gposVal, i int) {
	if i < 0 || i+1 >= len(gids) {
		return
	}
	r1, ok1 := lk.cursive[gids[i]]
	r2, ok2 := lk.cursive[gids[i+1]]
	if ok1 && ok2 && r1.hasExit && r2.hasEntry {
		adv := 0
		if int(gids[i]) < len(f.advances) {
			adv = int(f.advances[gids[i]])
		}
		out[i].xAdv += int16(int(r1.exit.x) - int(r2.entry.x) - adv)
		out[i+1].yPlace += r1.exit.y - r2.entry.y
	}
}

func (f *ttfFont) execGPOSLookup(lIdx int, gids []uint16, out []gposVal, depth int, budget *int) {
	if depth > 4 || *budget <= 0 || lIdx < 0 || lIdx >= len(f.layout.gposLookups) {
		return
	}
	lk := &f.layout.gposLookups[lIdx]
	switch lk.typ {
	case 1: // SinglePos
		for i, g := range gids {
			if *budget <= 0 {
				return
			}
			*budget--
			if v, ok := lk.single[g]; ok {
				out[i].xPlace += v.xPlace
				out[i].yPlace += v.yPlace
				out[i].xAdv += v.xAdv
				out[i].yAdv += v.yAdv
			}
		}
	case 2: // PairPos
		for i := 0; i+1 < len(gids); i++ {
			if *budget <= 0 {
				return
			}
			*budget--
			if pair, ok := lk.pair[uint32(gids[i])<<16|uint32(gids[i+1])]; ok {
				out[i].xPlace += pair[0].xPlace
				out[i].yPlace += pair[0].yPlace
				out[i].xAdv += pair[0].xAdv
				out[i].yAdv += pair[0].yAdv
				out[i+1].xPlace += pair[1].xPlace
				out[i+1].yPlace += pair[1].yPlace
				out[i+1].xAdv += pair[1].xAdv
				out[i+1].yAdv += pair[1].yAdv
			}
		}
	case 3: // CursivePos (align next glyph's entry anchor onto prev glyph's exit anchor)
		for i := 0; i+1 < len(gids); i++ {
			if *budget <= 0 {
				return
			}
			*budget--
			f.applyGPOSCursiveAt(lk, gids, out, i)
		}
	case 5: // MarkToLigature
		lastLig := uint16(0)
		hasLig := false
		for i, g := range gids {
			if *budget <= 0 {
				return
			}
			*budget--
			isLig := false
			for _, sub := range lk.markLigSubs {
				if _, ok := sub.ligAnchors[g]; ok {
					isLig = true
					break
				}
			}
			if isLig {
				lastLig, hasLig = g, true
				continue
			}
			if hasLig {
				matched := false
				for _, sub := range lk.markLigSubs {
					mr, hasM := sub.marks[g]
					comps, hasL := sub.ligAnchors[lastLig]
					if !hasM || !hasL || len(comps) == 0 || int(mr.class) >= len(comps[0]) {
						continue
					}
					anc := comps[0][mr.class]
					if !anc.valid || !mr.anchor.valid {
						continue
					}
					out[i].xPlace += anc.x - mr.anchor.x
					out[i].yPlace += anc.y - mr.anchor.y
					out[i].fromMarkLig = true
					matched = true
					break
				}
				if matched || f.isMarkGlyph(g) {
					continue
				}
				hasLig = false
				lastLig = 0
			}
		}
	case 7, 8: // ContextPos & ChainContextPos
		for pos := 0; pos < len(gids); {
			if *budget <= 0 {
				return
			}
			*budget--
			advanced := false
			for _, rule := range lk.context {
				if *budget <= 0 {
					return
				}
				*budget--
				if !matchContextRule(gids, pos, rule) {
					continue
				}
				matchLen := contextRuleMatchLen(rule)
				for _, act := range rule.actions {
					if *budget <= 0 {
						return
					}
					if int(act.seqIndex) >= matchLen {
						continue
					}
					target := pos + int(act.seqIndex)
					if target < 0 || target >= len(gids) {
						continue
					}
					f.execGPOSLookupAt(int(act.lookupIndex), gids, out, target, depth+1, budget)
				}
				pos += matchLen
				advanced = true
				break
			}
			if !advanced {
				pos++
			}
		}
	}
}

// execGPOSLookupAt applies a single GPOS lookup only at glyph index target
// (used by ContextPos/ChainContextPos sequence actions without looping over
// trailing glyphs).
func (f *ttfFont) execGPOSLookupAt(lIdx int, gids []uint16, out []gposVal, target, depth int, budget *int) {
	if depth > 4 || *budget <= 0 || lIdx < 0 || lIdx >= len(f.layout.gposLookups) || target < 0 || target >= len(gids) {
		return
	}
	*budget--
	lk := &f.layout.gposLookups[lIdx]
	switch lk.typ {
	case 1: // SinglePos
		if v, ok := lk.single[gids[target]]; ok {
			out[target].xPlace += v.xPlace
			out[target].yPlace += v.yPlace
			out[target].xAdv += v.xAdv
			out[target].yAdv += v.yAdv
		}
	case 2: // PairPos
		if target+1 < len(gids) {
			if pair, ok := lk.pair[uint32(gids[target])<<16|uint32(gids[target+1])]; ok {
				out[target].xPlace += pair[0].xPlace
				out[target].yPlace += pair[0].yPlace
				out[target].xAdv += pair[0].xAdv
				out[target].yAdv += pair[0].yAdv
				out[target+1].xPlace += pair[1].xPlace
				out[target+1].yPlace += pair[1].yPlace
				out[target+1].xAdv += pair[1].xAdv
				out[target+1].yAdv += pair[1].yAdv
			}
		}
	case 3: // CursivePos
		f.applyGPOSCursiveAt(lk, gids, out, target)
	case 5: // MarkToLigature
		j := target - 1
		for j >= 0 && f.isMarkGlyph(gids[j]) {
			j--
		}
		if j < 0 {
			return
		}
		ligGID := gids[j]
		for _, sub := range lk.markLigSubs {
			mr, hasM := sub.marks[gids[target]]
			comps, hasL := sub.ligAnchors[ligGID]
			if !hasM || !hasL || len(comps) == 0 || int(mr.class) >= len(comps[0]) {
				continue
			}
			anc := comps[0][mr.class]
			if !anc.valid || !mr.anchor.valid {
				continue
			}
			out[target].xPlace += anc.x - mr.anchor.x
			out[target].yPlace += anc.y - mr.anchor.y
			out[target].fromMarkLig = true
			break
		}
	case 7, 8: // Nested ContextPos / ChainContextPos at target only
		for _, rule := range lk.context {
			if *budget <= 0 {
				return
			}
			*budget--
			if !matchContextRule(gids, target, rule) {
				continue
			}
			matchLen := contextRuleMatchLen(rule)
			for _, act := range rule.actions {
				if *budget <= 0 {
					return
				}
				if int(act.seqIndex) >= matchLen {
					continue
				}
				subTarget := target + int(act.seqIndex)
				if subTarget < 0 || subTarget >= len(gids) {
					continue
				}
				f.execGPOSLookupAt(int(act.lookupIndex), gids, out, subTarget, depth+1, budget)
			}
			break
		}
	}
}

// markLigatureOffset returns the (dx, dy) font-unit displacement to attach
// markGID onto component compIdx of ligGID via GPOS LookupType 5.
func (f *ttfFont) markLigatureOffset(ligGID uint16, compIdx int, markGID uint16) (dx, dy int16, ok bool) {
	if f.layout == nil {
		return 0, 0, false
	}
	for _, lk := range f.layout.gposLookups {
		if lk.typ != 5 {
			continue
		}
		for _, sub := range lk.markLigSubs {
			mr, hasM := sub.marks[markGID]
			comps, hasL := sub.ligAnchors[ligGID]
			if !hasM || !hasL || compIdx < 0 || compIdx >= len(comps) || int(mr.class) >= len(comps[compIdx]) {
				continue
			}
			anc := comps[compIdx][mr.class]
			if !anc.valid || !mr.anchor.valid {
				continue
			}
			return anc.x - mr.anchor.x, anc.y - mr.anchor.y, true
		}
	}
	return 0, 0, false
}
