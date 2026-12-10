package gopdf

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func putBE16(b *bytes.Buffer, v uint16) {
	b.WriteByte(byte(v >> 8))
	b.WriteByte(byte(v))
}

func putBE32(b *bytes.Buffer, v uint32) {
	b.WriteByte(byte(v >> 24))
	b.WriteByte(byte(v >> 16))
	b.WriteByte(byte(v >> 8))
	b.WriteByte(byte(v))
}

// buildMinimalSFNT packs raw OpenType/TrueType tables into a valid SFNT binary.
func buildMinimalSFNT(sfntVersion uint32, tables map[string][]byte) []byte {
	tags := make([]string, 0, len(tables))
	for tag := range tables {
		tags = append(tags, tag)
	}
	// Deterministic sorted tag order per OpenType spec.
	for i := 0; i < len(tags); i++ {
		for j := i + 1; j < len(tags); j++ {
			if tags[j] < tags[i] {
				tags[i], tags[j] = tags[j], tags[i]
			}
		}
	}
	var hdr bytes.Buffer
	putBE32(&hdr, sfntVersion)
	putBE16(&hdr, uint16(len(tags)))
	putBE16(&hdr, 0)
	putBE16(&hdr, 0)
	putBE16(&hdr, 0)

	dataOff := 12 + len(tags)*16
	var body bytes.Buffer
	for _, tag := range tags {
		raw := tables[tag]
		hdr.WriteString(tag[:4])
		putBE32(&hdr, 0) // checksum
		putBE32(&hdr, uint32(dataOff+body.Len()))
		putBE32(&hdr, uint32(len(raw)))
		body.Write(raw)
		for body.Len()%4 != 0 {
			body.WriteByte(0)
		}
	}
	hdr.Write(body.Bytes())
	return hdr.Bytes()
}

func u16s(v int16) uint16 { return uint16(v) }

// buildSyntheticTTF constructs a minimal valid TrueType font with custom numGlyphs and cmap table.
func buildSyntheticTTF(numGlyphs int, cmapTable []byte) []byte {
	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head[0:], 0x00010000)
	binary.BigEndian.PutUint16(head[18:], 1000) // unitsPerEm
	binary.BigEndian.PutUint16(head[50:], 0)    // indexToLocFormat = short

	maxp := make([]byte, 6)
	binary.BigEndian.PutUint32(maxp[0:], 0x00005000)
	binary.BigEndian.PutUint16(maxp[4:], uint16(numGlyphs))

	hhea := make([]byte, 36)
	binary.BigEndian.PutUint32(hhea[0:], 0x00010000)
	binary.BigEndian.PutUint16(hhea[4:], 800)
	binary.BigEndian.PutUint16(hhea[6:], u16s(-200))
	binary.BigEndian.PutUint16(hhea[34:], uint16(numGlyphs)) // numberOfHMetrics

	hmtx := make([]byte, numGlyphs*4)
	for i := 0; i < numGlyphs; i++ {
		binary.BigEndian.PutUint16(hmtx[i*4:], 500)
	}

	loca := make([]byte, (numGlyphs+1)*2)
	glyf := make([]byte, 4)

	return buildMinimalSFNT(0x00010000, map[string][]byte{
		"head": head,
		"maxp": maxp,
		"hhea": hhea,
		"hmtx": hmtx,
		"loca": loca,
		"glyf": glyf,
		"cmap": cmapTable,
	})
}

func countNonWhiteInk(img image.Image) int {
	b := img.Bounds()
	ink := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if r < 0xF800 || g < 0xF800 || bl < 0xF800 {
				ink++
			}
		}
	}
	return ink
}

// ---------------------------------------------------------------------------
// [47] otCoverage.forEach limit==0 OOB panics across 12 GSUB/GPOS parsers
// ---------------------------------------------------------------------------

func TestAudit47_OTCoverageZeroLimit(t *testing.T) {
	// Coverage Format 1 with 3 glyphs [1, 2, 3].
	cov1 := []byte{0, 1, 0, 3, 0, 1, 0, 2, 0, 3}
	// Coverage Format 2 with range [1..3] starting at coverage index 100.
	cov2 := []byte{0, 2, 0, 1, 0, 1, 0, 3, 0, 100}

	// Direct otCoverage.forEach checks: limit==0 runs 0 times, limit<0 is unlimited.
	for name, cov := range map[string][]byte{"fmt1": cov1, "fmt2": cov2} {
		c := parseOTCoverageTable(cov, 0)
		b := otParseBudget{rem: 1000}
		called := 0
		c.forEach(0, &b, func(covIdx int, gid uint16) bool {
			called++
			return true
		})
		if called != 0 {
			t.Errorf("%s: forEach(limit=0) called %d times, want 0", name, called)
		}
		called = 0
		c.forEach(-1, &b, func(covIdx int, gid uint16) bool {
			called++
			return true
		})
		if called != 3 {
			t.Errorf("%s: forEach(limit=-1) called %d times, want 3", name, called)
		}
	}

	// Build subtables with count==0 and both Format 1 and Format 2 coverages and
	// verify none of the 12 GSUB/GPOS parsers panic.
	makeHeader := func(format, covOff, count uint16, extra []byte, cov []byte) []byte {
		var buf bytes.Buffer
		putBE16(&buf, format)
		putBE16(&buf, covOff)
		putBE16(&buf, count)
		buf.Write(extra)
		for buf.Len() < int(covOff) {
			buf.WriteByte(0)
		}
		buf.Write(cov)
		return buf.Bytes()
	}

	for _, cov := range [][]byte{cov1, cov2} {
		layout := &otLayout{}
		b := &otParseBudget{rem: 10000, maxGID: 20}

		// 1. parseGSUBSingleSubtable (Format 2, glyphCount=0)
		st := makeHeader(2, 6, 0, nil, cov)
		parseGSUBSingleSubtable(st, 0, "init", layout, b)

		// 2. parseGSUBLigatureSubtable (Format 1, ligSetCount=0)
		st = makeHeader(1, 6, 0, nil, cov)
		parseGSUBLigatureSubtable(st, 0, layout, b)

		// 3. parseGSUBSingleInto (Format 2, glyphCount=0)
		st = makeHeader(2, 6, 0, nil, cov)
		parseGSUBSingleInto(st, 0, &gsubLookup{typ: 1}, b)

		// 4. parseGSUBMultipleSubtable (Format 1, seqCount=0)
		st = makeHeader(1, 6, 0, nil, cov)
		parseGSUBMultipleSubtable(st, 0, &gsubLookup{typ: 2}, b)

		// 5. parseGSUBAlternateSubtable (Format 1, altSetCount=0)
		st = makeHeader(1, 6, 0, nil, cov)
		parseGSUBAlternateSubtable(st, 0, &gsubLookup{typ: 3}, b)

		// 6. parseGSUBContextSubtable (Format 1, ruleSetCount=0)
		st = makeHeader(1, 6, 0, nil, cov)
		parseGSUBContextSubtable(st, 0, &gsubLookup{typ: 5}, b)

		// 7. parseGSUBChainContextSubtable (Format 1, ruleSetCount=0)
		st = makeHeader(1, 6, 0, nil, cov)
		parseGSUBChainContextSubtable(st, 0, &gsubLookup{typ: 6}, b)

		// 8. parseGSUBReverseChainSubtable (Format 1, backtrack=0, lookahead=0, subCount=0)
		var rcs bytes.Buffer
		putBE16(&rcs, 1)  // format
		putBE16(&rcs, 10) // covOff
		putBE16(&rcs, 0)  // btCount
		putBE16(&rcs, 0)  // laCount
		putBE16(&rcs, 0)  // subCount
		rcs.Write(cov)
		parseGSUBReverseChainSubtable(rcs.Bytes(), 0, &gsubLookup{typ: 8}, b)

		// 9. parseGPOSSingleSubtable (Format 2, valFmt=1, valCount=0)
		var gpos1 bytes.Buffer
		putBE16(&gpos1, 2) // format
		putBE16(&gpos1, 8) // covOff
		putBE16(&gpos1, 1) // valueFormat (xPlace)
		putBE16(&gpos1, 0) // valueCount = 0
		gpos1.Write(cov)
		parseGPOSSingleSubtable(gpos1.Bytes(), 0, &gposLookup{typ: 1}, b)

		// 10. parseGPOSPairInto (Format 1, pairSetCount=0)
		var gpos2 bytes.Buffer
		putBE16(&gpos2, 1)  // format
		putBE16(&gpos2, 10) // covOff
		putBE16(&gpos2, 4)  // vf1 (xAdv)
		putBE16(&gpos2, 0)  // vf2
		putBE16(&gpos2, 0)  // pairSetCount = 0
		gpos2.Write(cov)
		parseGPOSPairInto(gpos2.Bytes(), 0, &gposLookup{typ: 2}, b)

		// 11. parseGPOSCursiveSubtable (Format 1, entryExitCount=0)
		st = makeHeader(1, 6, 0, nil, cov)
		parseGPOSCursiveSubtable(st, 0, &gposLookup{typ: 3}, b)

		// 12. parseGPOSMarkAttachSubtable (Format 1, markArray count=0 / baseArray count=0)
		var markSub bytes.Buffer
		putBE16(&markSub, 1)  // format
		putBE16(&markSub, 12) // markCovOff
		putBE16(&markSub, 12) // baseCovOff
		putBE16(&markSub, 1)  // classCount
		putBE16(&markSub, uint16(12+len(cov)))
		putBE16(&markSub, uint16(12+len(cov)))
		markSub.Write(cov)
		putBE16(&markSub, 0) // count = 0
		parseGPOSMarkAttachSubtable(markSub.Bytes(), 0, false, layout, b)

		// 13. parseGPOSMarkLigSubtable (Format 1, ligCount=0)
		parseGPOSMarkLigSubtable(markSub.Bytes(), 0, &gposLookup{typ: 5}, b)
	}

	// Verify Format 1 unlimited (-1) callers still parse all covered glyphs.
	var singleFmt1 bytes.Buffer
	putBE16(&singleFmt1, 1) // format 1
	putBE16(&singleFmt1, 6) // covOff
	putBE16(&singleFmt1, 5) // delta = +5
	singleFmt1.Write(cov1)
	b := &otParseBudget{rem: 1000, maxGID: 20}
	lk1 := &gsubLookup{typ: 1}
	parseGSUBSingleInto(singleFmt1.Bytes(), 0, lk1, b)
	if lk1.single[1] != 6 || lk1.single[2] != 7 || lk1.single[3] != 8 {
		t.Errorf("GSUB Single Format 1 failed: got %v", lk1.single)
	}

	var gposSingleFmt1 bytes.Buffer
	putBE16(&gposSingleFmt1, 1) // format 1
	putBE16(&gposSingleFmt1, 8) // covOff
	putBE16(&gposSingleFmt1, 4) // vf = xAdv
	putBE16(&gposSingleFmt1, 25)
	gposSingleFmt1.Write(cov1)
	glk := &gposLookup{typ: 1}
	parseGPOSSingleSubtable(gposSingleFmt1.Bytes(), 0, glk, b)
	if glk.single[1].xAdv != 25 || glk.single[3].xAdv != 25 {
		t.Errorf("GPOS Single Format 1 failed: got %v", glk.single)
	}
}

// ---------------------------------------------------------------------------
// [48] Heap OOM bombs in Ligature, Multiple, Alternate, ReverseChain parsers
// ---------------------------------------------------------------------------

func TestAudit48_GSUBBudgetOOMBombs(t *testing.T) {
	// 1. LigatureSubst: 100 ligatures all sharing a Ligature table with compCount=2000.
	const nLig = 100
	const compCount = 2000
	var ligBuf bytes.Buffer
	putBE16(&ligBuf, 1) // format
	putBE16(&ligBuf, 8) // covOff
	putBE16(&ligBuf, 1) // ligSetCount = 1
	ligSetOff := 8 + 6  // after 1-glyph cov1 (6 bytes)
	putBE16(&ligBuf, uint16(ligSetOff))
	// cov1: 1 glyph (gid 1)
	putBE16(&ligBuf, 1)
	putBE16(&ligBuf, 1)
	putBE16(&ligBuf, 1)
	// LigatureSet: nLig offsets all pointing to the same Ligature table.
	ligRelOff := 2 + nLig*2
	putBE16(&ligBuf, nLig)
	for i := 0; i < nLig; i++ {
		putBE16(&ligBuf, uint16(ligRelOff))
	}
	// Ligature table: ligGlyph=2, compCount=2000, followed by 1999 components.
	putBE16(&ligBuf, 2)
	putBE16(&ligBuf, compCount)
	for i := 1; i < compCount; i++ {
		putBE16(&ligBuf, 3)
	}
	layout := &otLayout{}
	b := &otParseBudget{rem: 5000, maxGID: 100}
	parseGSUBLigatureSubtable(ligBuf.Bytes(), 0, layout, b)
	if b.rem > 0 {
		t.Errorf("LigatureSubst did not charge compCount to budget: rem=%d", b.rem)
	}
	totalComps := 0
	for _, ligs := range layout.ligatures {
		for _, l := range ligs {
			totalComps += len(l.components)
		}
	}
	if totalComps > 5000 {
		t.Errorf("LigatureSubst exceeded budget: allocated %d comps > 5000", totalComps)
	}

	// 2. MultipleSubst & AlternateSubst: 50 glyphs sharing a Sequence/AlternateSet of 2000 glyphs.
	buildSharedList := func() []byte {
		var buf bytes.Buffer
		const nCov = 50
		const gc = 2000
		covOff := 6 + nCov*2
		seqOff := covOff + 4 + nCov*2
		putBE16(&buf, 1)
		putBE16(&buf, uint16(covOff))
		putBE16(&buf, nCov)
		for i := 0; i < nCov; i++ {
			putBE16(&buf, uint16(seqOff))
		}
		putBE16(&buf, 1) // cov format 1
		putBE16(&buf, nCov)
		for i := 0; i < nCov; i++ {
			putBE16(&buf, uint16(i+1))
		}
		putBE16(&buf, gc)
		for i := 0; i < gc; i++ {
			putBE16(&buf, 2)
		}
		return buf.Bytes()
	}
	sharedData := buildSharedList()
	bMult := &otParseBudget{rem: 5000, maxGID: 100}
	lkMult := &gsubLookup{typ: 2}
	parseGSUBMultipleSubtable(sharedData, 0, lkMult, bMult)
	if bMult.rem > 0 {
		t.Errorf("MultipleSubst did not charge gc to budget: rem=%d", bMult.rem)
	}
	if len(lkMult.multiple) > 3 {
		t.Errorf("MultipleSubst kept %d entries of 2000 glyphs with budget 5000", len(lkMult.multiple))
	}
	bAlt := &otParseBudget{rem: 5000, maxGID: 100}
	lkAlt := &gsubLookup{typ: 3}
	parseGSUBAlternateSubtable(sharedData, 0, lkAlt, bAlt)
	if bAlt.rem > 0 {
		t.Errorf("AlternateSubst did not charge gc to budget: rem=%d", bAlt.rem)
	}
	if len(lkAlt.alternate) > 3 {
		t.Errorf("AlternateSubst kept %d entries of 2000 glyphs with budget 5000", len(lkAlt.alternate))
	}

	// 3. ReverseChainSingleSubst: empty coverage + huge subCount=4000.
	var rcs bytes.Buffer
	const subCount = 4000
	covOff := 10 + subCount*2
	putBE16(&rcs, 1)
	putBE16(&rcs, uint16(covOff))
	putBE16(&rcs, 0) // btCount
	putBE16(&rcs, 0) // laCount
	putBE16(&rcs, subCount)
	for i := 0; i < subCount; i++ {
		putBE16(&rcs, 1)
	}
	// Empty Format 1 coverage (glyphCount=0)
	putBE16(&rcs, 1)
	putBE16(&rcs, 0)
	bRev := &otParseBudget{rem: 1000, maxGID: 100}
	lkRev := &gsubLookup{typ: 8}
	parseGSUBReverseChainSubtable(rcs.Bytes(), 0, lkRev, bRev)
	if len(lkRev.reverse) != 0 {
		t.Errorf("ReverseChain with empty coverage added rule: %+v", lkRev.reverse)
	}
}

// ---------------------------------------------------------------------------
// [49] Unbudgeted CPU DoS in otFeatureLookups and Context/ChainContext loops
// ---------------------------------------------------------------------------

func TestAudit49_OTLayoutUnbudgetedLoops(t *testing.T) {
	// 1. otFeatureLookups with 2,000 duplicate feature records pointing to the same
	// Feature table containing 500 lookup indices.
	const nFeat = 2000
	const nLkp = 500
	var tbl bytes.Buffer
	// Minimal GPOS/GSUB header: version(4) + scriptListOff(2) + featListOff(2) + lookupListOff(2)
	putBE32(&tbl, 0x00010000)
	putBE16(&tbl, 0)  // scriptListOff
	putBE16(&tbl, 10) // featListOff
	putBE16(&tbl, 0)  // lookupListOff
	// FeatureList at offset 10: featureCount + nFeat*(4+2)
	putBE16(&tbl, nFeat)
	featTableRelOff := 2 + nFeat*6
	for i := 0; i < nFeat; i++ {
		tbl.WriteString("kern")
		putBE16(&tbl, uint16(featTableRelOff))
	}
	// Single shared Feature table: params(2) + lookupCount(2) + nLkp*2
	putBE16(&tbl, 0)
	putBE16(&tbl, nLkp)
	for i := 0; i < nLkp; i++ {
		putBE16(&tbl, uint16(i))
	}

	b := &otParseBudget{rem: 10000}
	got := otFeatureLookups(tbl.Bytes(), 10, map[string]bool{"kern": true}, b)
	if len(got) != nLkp {
		t.Errorf("otFeatureLookups got %d lookups, want %d", len(got), nLkp)
	}
	// Budget spent should be ~nFeat + nLkp (2500), NOT nFeat*nLkp (1,000,000)!
	spent := 10000 - b.rem
	if spent > nFeat+nLkp+10 {
		t.Errorf("otFeatureLookups did not deduplicate feature offsets: spent=%d", spent)
	}

	// 2. ContextSubst Format 1 with 1,000 invalid rules (glyphCount==0) must consume budget.
	var ctx bytes.Buffer
	const nRules = 1000
	covOff := 8
	rsOff := covOff + 6
	putBE16(&ctx, 1) // format 1
	putBE16(&ctx, uint16(covOff))
	putBE16(&ctx, 1)             // ruleSetCount
	putBE16(&ctx, uint16(rsOff)) // ruleSet[0]
	// cov1 with 1 glyph
	putBE16(&ctx, 1)
	putBE16(&ctx, 1)
	putBE16(&ctx, 1)
	// RuleSet: nRules offsets pointing to invalid rule (glyphCount=0, substCount=0)
	ruleRelOff := 2 + nRules*2
	putBE16(&ctx, nRules)
	for i := 0; i < nRules; i++ {
		putBE16(&ctx, uint16(ruleRelOff))
	}
	putBE16(&ctx, 0) // glyphCount == 0 (invalid)
	putBE16(&ctx, 0) // substCount == 0

	bCtx := &otParseBudget{rem: 100, maxGID: 20}
	parseGSUBContextSubtable(ctx.Bytes(), 0, &gsubLookup{typ: 5}, bCtx)
	if bCtx.rem > 0 {
		t.Errorf("ContextSubst invalid rules did not exhaust budget: rem=%d", bCtx.rem)
	}

	// 3. ChainContextSubst Format 1 with invalid rules (bt=0, in=0, la=0, subst=0) must consume budget.
	var chain bytes.Buffer
	putBE16(&chain, 1)
	putBE16(&chain, uint16(covOff))
	putBE16(&chain, 1)
	putBE16(&chain, uint16(rsOff))
	putBE16(&chain, 1)
	putBE16(&chain, 1)
	putBE16(&chain, 1)
	putBE16(&chain, nRules)
	for i := 0; i < nRules; i++ {
		putBE16(&chain, uint16(ruleRelOff))
	}
	putBE16(&chain, 0) // btCount
	putBE16(&chain, 0) // inCount == 0 (invalid)
	putBE16(&chain, 0) // laCount
	putBE16(&chain, 0) // substCount
	bChain := &otParseBudget{rem: 100, maxGID: 20}
	parseGSUBChainContextSubtable(chain.Bytes(), 0, &gsubLookup{typ: 6}, bChain)
	if bChain.rem > 0 {
		t.Errorf("ChainContextSubst invalid rules did not exhaust budget: rem=%d", bChain.rem)
	}

	// 4. otCoverage.forEach skipped Format 2 ranges must consume budget.
	var skipCov bytes.Buffer
	const nSkipRanges = 100
	putBE16(&skipCov, 2)           // format 2
	putBE16(&skipCov, nSkipRanges) // 100 skipped ranges
	for i := 0; i < nSkipRanges; i++ {
		putBE16(&skipCov, uint16(i*2+1))
		putBE16(&skipCov, uint16(i*2+2))
		putBE16(&skipCov, uint16(100+i*2)) // startCoverageIndex >= limit(5)
	}
	c := parseOTCoverageTable(skipCov.Bytes(), 0)
	bCov := &otParseBudget{rem: 50}
	c.forEach(5, bCov, func(int, uint16) bool { return true })
	if bCov.rem > 0 {
		t.Errorf("otCoverage.forEach skipped ranges did not charge budget: rem=%d", bCov.rem)
	}
}

// ---------------------------------------------------------------------------
// [50] execGPOSLookup ContextPos/ChainContextPos target isolation & budget
// ---------------------------------------------------------------------------

func TestAudit50_GPOSContextLookupTargetAndBudget(t *testing.T) {
	f := &ttfFont{
		numGlyphs: 10,
		layout: &otLayout{
			gposLookups: []gposLookup{
				{
					typ:    1, // SinglePos: +50 xAdv on gid 1
					single: map[uint16]gposVal{1: {xAdv: 50}},
				},
				{
					typ: 7, // ContextPos: [1, 2] -> apply lookup 0 at seqIndex=0, plus out-of-range seqIndex=5
					context: []gsubContextRule{
						{
							input: [][]uint16{{1}, {2}},
							actions: []gsubSeqLookup{
								{seqIndex: 0, lookupIndex: 0},
								{seqIndex: 5, lookupIndex: 0}, // >= matchLen (2): must be ignored!
							},
						},
					},
				},
			},
			activeGPOSLookups: []int{1},
		},
	}

	// String [1, 2, 1, 1]: ONLY position 0 matches [1, 2]; trailing positions 2 and 3 must NOT be touched.
	adj := f.applyGPOS([]uint16{1, 2, 1, 1})
	if adj[0].xAdv != 50 {
		t.Errorf("adj[0].xAdv = %d, want 50", adj[0].xAdv)
	}
	if adj[1].xAdv != 0 || adj[2].xAdv != 0 || adj[3].xAdv != 0 {
		t.Errorf("ContextPos corrupted trailing glyphs: adj = %+v", adj)
	}

	// Self-referencing ContextPos with 4 actions on 12 glyphs must terminate cleanly via step budget.
	selfFont := &ttfFont{
		numGlyphs: 10,
		layout: &otLayout{
			gposLookups: []gposLookup{
				{
					typ: 7,
					context: []gsubContextRule{
						{
							input: [][]uint16{{1}, {1}},
							actions: []gsubSeqLookup{
								{seqIndex: 0, lookupIndex: 0},
								{seqIndex: 0, lookupIndex: 0},
								{seqIndex: 0, lookupIndex: 0},
								{seqIndex: 0, lookupIndex: 0},
							},
						},
					},
				},
			},
			activeGPOSLookups: []int{0},
		},
	}
	gids := make([]uint16, 12)
	for i := range gids {
		gids[i] = 1
	}
	_ = selfFont.applyGPOS(gids)
}

// ---------------------------------------------------------------------------
// [51] GSUB MultipleSubst numGlyphs validation and output length cap
// ---------------------------------------------------------------------------

func TestAudit51_GSUBMultipleSubstBoundsAndCap(t *testing.T) {
	// 1. Out-of-range glyph IDs in MultipleSubst must be rejected (never panic in WriteTo).
	f := &ttfFont{
		numGlyphs: 5,
		advances:  []uint16{500, 500, 500, 500, 500},
		layout: &otLayout{
			lookups: []gsubLookup{
				{
					typ:      2,
					multiple: map[uint16][]uint16{1: {2, 999}}, // 999 >= numGlyphs
				},
			},
			activeLookups: []int{0},
		},
	}
	out, _ := f.applyGSUB([]uint16{1}, []rune{'A'})
	for _, g := range out {
		if int(g) >= f.numGlyphs {
			t.Errorf("MultipleSubst emitted out-of-range GID %d (numGlyphs=%d)", g, f.numGlyphs)
		}
	}

	// 2. Exponential expansion: 25 chained doubling MultipleSubst lookups must stay capped.
	lookups := make([]gsubLookup, 25)
	active := make([]int, 25)
	for i := range lookups {
		lookups[i] = gsubLookup{
			typ:      2,
			multiple: map[uint16][]uint16{1: {1, 1}},
		}
		active[i] = i
	}
	fExp := &ttfFont{
		numGlyphs: 10,
		layout: &otLayout{
			lookups:       lookups,
			activeLookups: active,
		},
	}
	seed := []uint16{1, 1, 1, 1}
	runes := []rune{'a', 'b', 'c', 'd'}
	res, _ := fExp.applyGSUB(seed, runes)
	maxAllowed := len(seed) * 16
	if maxAllowed < 1024 {
		maxAllowed = 1024
	}
	if len(res) > maxAllowed {
		t.Errorf("MultipleSubst exponential expansion uncapped: got %d > %d", len(res), maxAllowed)
	}
}

// ---------------------------------------------------------------------------
// [52] reorderBiDi max_depth=125 cap and FSI (U+2068)
// ---------------------------------------------------------------------------

func TestAudit52_BiDiMaxDepthAndFSI(t *testing.T) {
	// 1. 2,000 leading LRE characters must complete quickly and preserve trailing text.
	deep := strings.Repeat("\u202A", 2000) + "Hello"
	got := reorderBiDi(deep, DirLTR)
	if !strings.HasSuffix(got, "Hello") {
		t.Errorf("deep LRE corrupted trailing text: got len=%d", len(got))
	}

	// 2. FSI with LTR inside RTL paragraph keeps LTR text unreversed.
	fsiLTR := "שלום \u2068Hello\u2069 עולם"
	gotLTR := reorderBiDi(fsiLTR, DirRTL)
	if !strings.Contains(gotLTR, "Hello") {
		t.Errorf("FSI LTR inside RTL reversed Hello: got %q", gotLTR)
	}

	// 3. FSI with RTL inside LTR paragraph reverses Hebrew without leaking direction to B.
	fsiRTL := "A \u2068שלום\u2069 B"
	gotRTL := reorderBiDi(fsiRTL, DirLTR)
	if !strings.HasPrefix(gotRTL, "A ") || !strings.HasSuffix(gotRTL, " B") || !strings.Contains(gotRTL, "םולש") {
		t.Errorf("FSI RTL inside LTR wrong: got %q", gotRTL)
	}

	// 4. PDF inside an isolate must NOT prematurely close the isolate.
	isoPDF := "A \u2067שלום\u202C עולם\u2069 B"
	gotIso := reorderBiDi(isoPDF, DirLTR)
	if !strings.HasPrefix(gotIso, "A ") || !strings.HasSuffix(gotIso, " B") {
		t.Errorf("PDF leaked out of isolate: got %q", gotIso)
	}
}

// ---------------------------------------------------------------------------
// [53] showShapedTTFText preserves 2nd+ MultipleSubst glyphs in usage, /W, subset
// ---------------------------------------------------------------------------

func TestAudit53_MultipleSubstFontUsage(t *testing.T) {
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	gidA, okA := baseFont.ttf.cmap['A']
	gidB, okB := baseFont.ttf.cmap['B']
	if !okA || !okB || gidA == gidB {
		t.Skip("system font missing distinct A and B")
	}

	// Clone font and attach a MultipleSubst lookup: gidA -> [gidA, gidB].
	ttfCopy := *baseFont.ttf
	ttfCopy.layout = &otLayout{
		lookups: []gsubLookup{{
			typ:      2,
			multiple: map[uint16][]uint16{gidA: {gidA, gidB}},
		}},
		activeLookups: []int{0},
	}
	f := *baseFont
	f.ttf = &ttfCopy

	doc := New()
	p := doc.AddPage()
	p.SetFont(&f, 14)
	p.DrawShapedText(72, 700, "A", DirLTR)

	usage := doc.fontUsage[doc.fontIndex[&f]]
	if _, ok := usage[gidA]; !ok {
		t.Fatalf("gidA (%d) missing from fontUsage", gidA)
	}
	if _, ok := usage[gidB]; !ok {
		t.Fatalf("2nd MultipleSubst glyph gidB (%d) missing from fontUsage!", gidB)
	}

	pdfBytes := docBytes(t, doc)
	checkWithQPDF(t, pdfBytes, "")

	// Re-parse and render: both glyphs must draw ink pixels.
	r := NewReaderOrFail(t, pdfBytes)
	img, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 96, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPageDetail: %v", err)
	}
	if rep.Glyphs != 2 {
		t.Errorf("RenderPageDetail drew %d glyphs, want 2 (gidA + gidB)", rep.Glyphs)
	}
	if ink := countNonWhiteInk(img); ink == 0 {
		t.Error("RenderPageDetail produced 0 ink pixels")
	}
}

// ---------------------------------------------------------------------------
// [54] showShapedTTFText restores horizontal pen after GPOS mark & emits Ts
// ---------------------------------------------------------------------------

func TestAudit54_ShapedTextPenRestoreAndRise(t *testing.T) {
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	gidA := baseFont.ttf.cmap['A']
	gidB := baseFont.ttf.cmap['B']
	gidM := baseFont.ttf.cmap['\'']
	if gidA == 0 || gidB == 0 || gidM == 0 {
		t.Skip("system font missing A, B, or '")
	}

	ttfCopy := *baseFont.ttf
	// Configure MarkToBase: gidA base anchor (200, 600), gidM mark anchor (50, 400).
	// dx = 200 - 50 = 150; dy = 600 - 400 = +200 (non-zero rise!).
	ttfCopy.layout = &otLayout{
		markToBaseSubs: []otMarkAttachSub{{
			marks:   map[uint16]otMarkRec{gidM: {class: 0, anchor: otAnchor{x: 50, y: 400, valid: true}}},
			anchors: map[uint16][]otAnchor{gidA: {{x: 200, y: 600, valid: true}}},
		}},
	}
	f := *baseFont
	f.ttf = &ttfCopy

	doc := New()
	p := doc.AddPage()
	p.SetFont(&f, 12)
	stream := p.showShapedTTFText("A'B")

	if !strings.Contains(stream, " Ts ") {
		t.Errorf("expected non-zero vertical mark offset to emit Ts operator; got: %s", stream)
	}
	if !strings.Contains(stream, " 0 Ts ") && !strings.HasSuffix(strings.TrimSpace(stream), "0 Ts") {
		t.Errorf("expected text rise reset '0 Ts' after mark; got: %s", stream)
	}
	// Verify compensating horizontal TJ shift restores pen before 'B' (must have both a positive and negative TJ shift).
	if !strings.Contains(stream, "[-") {
		t.Errorf("expected compensating negative TJ shift restoring pen before 'B'; got: %s", stream)
	}

	// Render and verify the content stream is valid PDF and extracts/draws cleanly.
	p.DrawShapedText(72, 700, "A'B", DirLTR)
	pdfBytes := docBytes(t, doc)
	checkWithQPDF(t, pdfBytes, "")

	// Verify horizontal advance of B is NOT collapsed onto A: total horizontal pen
	// shift (sum of TJ numeric adjustments + mark advance) must restore pen to
	// logicalX before B.
	r := NewReaderOrFail(t, pdfBytes)
	_, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 96, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPageDetail: %v", err)
	}
	if rep.Glyphs < 3 {
		t.Errorf("expected >= 3 glyphs rendered, got %d", rep.Glyphs)
	}
}

// ---------------------------------------------------------------------------
// [55] reorderBiDi Rule L3: RTL combining marks stay after their own base
// ---------------------------------------------------------------------------

func TestAudit55_BiDiRuleL3CombiningMarks(t *testing.T) {
	// Hebrew word with niqqud: Shin+Qamats, Lamed+Holam, Final Mem.
	heb := "ש\u05B8ל\u05B9ם"
	got := reorderBiDi(heb, DirRTL)
	// Visual RTL order of bases is: ם, ל, ש — and each mark must follow its OWN base!
	want := "םל\u05B9ש\u05B8"
	if got != want {
		t.Errorf("Hebrew L3 = %x (%q), want %x (%q)", []rune(got), got, []rune(want), want)
	}

	// Arabic with two marks on one base (shadda + fatha) followed by second base + damma.
	arab := "ب\u0651\u064Eت\u064F"
	gotA := reorderBiDi(arab, DirRTL)
	wantA := "ت\u064Fب\u0651\u064E"
	if gotA != wantA {
		t.Errorf("Arabic L3 = %x (%q), want %x (%q)", []rune(gotA), gotA, []rune(wantA), wantA)
	}
}

// ---------------------------------------------------------------------------
// [56] BiDi UAX #9: paired brackets N0, BOM DirAuto, Arabic separators, newlines, W5 ET
// ---------------------------------------------------------------------------

func TestAudit56_BiDiUAX9Fixes(t *testing.T) {
	// 1. Paired brackets N0
	if got := reorderBiDi("Hello (world)", DirRTL); got != "Hello (world)" {
		t.Errorf("N0 RTL-base LTR-brackets = %q, want %q", got, "Hello (world)")
	}
	if got := reorderBiDi("שלום (עולם)", DirLTR); got != "(םלוע) םולש" {
		t.Errorf("N0 LTR-base RTL-brackets = %q, want %q", got, "(םלוע) םולש")
	}

	// 2. BOM under DirAuto must stay LTR (U+FEFF is BN, not AL; does not trigger RTL)
	if got := reorderBiDi("\uFEFFHello (world)", DirAuto); got != "Hello (world)" {
		t.Errorf("BOM DirAuto = %q, want %q", got, "Hello (world)")
	}

	// 3. Arabic decimal/thousands separators (U+066B, U+066C) preserve numeric order
	gotDec := reorderBiDi("الرقم ١٫٥", DirRTL)
	if !strings.Contains(gotDec, "١٫٥") {
		t.Errorf("Arabic decimal reversed: got %q", gotDec)
	}
	gotThou := reorderBiDi("١٬٠٠٠", DirRTL)
	if gotThou != "١٬٠٠٠" {
		t.Errorf("Arabic thousands reversed: got %q, want %q", gotThou, "١٬٠٠٠")
	}

	// 4. Newlines split paragraphs independently
	if got := reorderBiDi("שלום\nעולם", DirRTL); got != "םולש\nםלוע" {
		t.Errorf("BiDi newline = %q, want %q", got, "םולש\nםלוע")
	}

	// 5. W5 contiguous ET run before EN
	if got := reorderBiDi("שלום $$100", DirRTL); got != "$$100 םולש" {
		t.Errorf("BiDi W5 ET run = %q, want %q", got, "$$100 םולש")
	}
}

// ---------------------------------------------------------------------------
// [57] GPOS MarkToBase/MarkToMark/MarkToLigature subtables, NULL anchor, hasLig
// ---------------------------------------------------------------------------

func TestAudit57_GPOSMarkSubtablesAndNullAnchor(t *testing.T) {
	// 1. Two MarkToBase subtables for the same base glyph (gid 1) must not overwrite each other.
	f := &ttfFont{
		numGlyphs: 10,
		layout: &otLayout{
			markToBaseSubs: []otMarkAttachSub{
				{
					marks:   map[uint16]otMarkRec{2: {class: 0, anchor: otAnchor{x: 10, y: 10, valid: true}}},
					anchors: map[uint16][]otAnchor{1: {{x: 100, y: 700, valid: true}}},
				},
				{
					marks:   map[uint16]otMarkRec{3: {class: 0, anchor: otAnchor{x: 20, y: 20, valid: true}}},
					anchors: map[uint16][]otAnchor{1: {{x: 300, y: -100, valid: true}}},
				},
			},
		},
	}
	dx1, dy1, ok1 := f.markOffset(1, 2)
	if !ok1 || dx1 != 90 || dy1 != 690 {
		t.Errorf("subtable 0 mark wrong: got (%d,%d,%v), want (90,690,true)", dx1, dy1, ok1)
	}
	dx2, dy2, ok2 := f.markOffset(1, 3)
	if !ok2 || dx2 != 280 || dy2 != -120 {
		t.Errorf("subtable 1 mark wrong (overwritten?): got (%d,%d,%v), want (280,-120,true)", dx2, dy2, ok2)
	}

	// 2. NULL anchor offset (aOff == 0) must stay invalid and NOT attach at (0,0).
	var sub bytes.Buffer
	// MarkToBase subtable: markCov={gid 2}, baseCov={gid 1}, classCount=1,
	// markArray has valid anchor (50,50), baseArray has NULL anchor offset (0)!
	putBE16(&sub, 1)  // format
	putBE16(&sub, 12) // markCovOff
	putBE16(&sub, 18) // baseCovOff
	putBE16(&sub, 1)  // classCount
	putBE16(&sub, 24) // markArrayOff
	putBE16(&sub, 36) // baseArrayOff
	// markCov at 12 (6 bytes): gid 2
	putBE16(&sub, 1)
	putBE16(&sub, 1)
	putBE16(&sub, 2)
	// baseCov at 18 (6 bytes): gid 1
	putBE16(&sub, 1)
	putBE16(&sub, 1)
	putBE16(&sub, 1)
	// markArray at 24 (12 bytes): count=1, class=0, anchorOff=6 -> Anchor fmt1 (50, 50)
	putBE16(&sub, 1)
	putBE16(&sub, 0)
	putBE16(&sub, 6)
	putBE16(&sub, 1)
	putBE16(&sub, 50)
	putBE16(&sub, 50)
	// baseArray at 36 (4 bytes): count=1, anchorOff=0 (NULL!)
	putBE16(&sub, 1)
	putBE16(&sub, 0)

	fNull := &ttfFont{numGlyphs: 10, layout: &otLayout{}}
	b := &otParseBudget{rem: 1000, maxGID: 10}
	parseGPOSMarkAttachSubtable(sub.Bytes(), 0, false, fNull.layout, b)
	if len(fNull.layout.markToBaseSubs) > 0 && len(fNull.layout.markToBaseSubs[0].anchors[1]) > 0 && fNull.layout.markToBaseSubs[0].anchors[1][0].valid {
		t.Errorf("NULL base anchor parsed as valid: %+v", fNull.layout.markToBaseSubs[0].anchors[1][0])
	}
	if dx, dy, ok := fNull.markOffset(1, 2); ok || dx != 0 || dy != 0 {
		t.Errorf("NULL base anchor attached at bogus (%d,%d,%v)", dx, dy, ok)
	}

	// 3. MarkToLigature must reset hasLig when a non-ligature base intervenes.
	fLig := &ttfFont{
		numGlyphs: 10,
		layout: &otLayout{
			gposLookups: []gposLookup{{
				typ: 5,
				markLigSubs: []gposMarkLigSub{{
					marks:      map[uint16]otMarkRec{3: {class: 0, anchor: otAnchor{x: 0, y: 0, valid: true}}},
					ligAnchors: map[uint16][][]otAnchor{1: {{{x: 250, y: 400, valid: true}}}},
				}},
			}},
			activeGPOSLookups: []int{0},
		},
	}
	// Sequence: lig(1), regularBase(2), mark(3) -> mark(3) belongs to base(2), NOT lig(1)!
	adjLig := fLig.applyGPOS([]uint16{1, 2, 3})
	if adjLig[2].fromMarkLig || adjLig[2].xPlace != 0 || adjLig[2].yPlace != 0 {
		t.Errorf("MarkToLigature leaked hasLig across intervening base glyph: got %+v", adjLig[2])
	}
}

// ---------------------------------------------------------------------------
// [58] GPOS CursivePos subtracts glyph advance width
// ---------------------------------------------------------------------------

func TestAudit58_GPOSCursiveSubAdvance(t *testing.T) {
	f := &ttfFont{
		numGlyphs: 5,
		advances:  []uint16{500, 600, 400, 0, 0},
		layout: &otLayout{
			gposLookups: []gposLookup{{
				typ: 3,
				cursive: map[uint16]gposCursiveRec{
					1: {hasExit: true, exit: otAnchor{x: 500, y: 0, valid: true}},
					2: {hasEntry: true, entry: otAnchor{x: 100, y: 0, valid: true}},
				},
			}},
			activeGPOSLookups: []int{0},
		},
	}
	adj := f.applyGPOS([]uint16{1, 2})
	// Desired distance from gid 1 origin to gid 2 origin is exit.x - entry.x = 400.
	// Since gid 1 already advances by 600, xAdv delta must be 400 - 600 = -200!
	if adj[0].xAdv != -200 {
		t.Errorf("CursivePos xAdv = %d, want -200 (exit.x-entry.x-adv)", adj[0].xAdv)
	}
}

// ---------------------------------------------------------------------------
// [59] fontInfo.loadCIDWidths overflow & cap (/W and /W2)
// ---------------------------------------------------------------------------

func TestAudit59_LoadCIDWidthsBoundsAndCap(t *testing.T) {
	fi := &fontInfo{widths: make(map[uint32]float64)}
	// Malicious /W with MaxInt64, MinInt64..0, and repeated full 0..65535 ranges.
	wArr := Array{
		int64(math.MaxInt64), int64(math.MaxInt64), int64(500),
		int64(math.MinInt64), int64(0), int64(500),
		int64(0), int64(65535), int64(600),
		int64(0), int64(65535), int64(700),
	}
	w2Arr := Array{
		int64(math.MaxInt64), int64(math.MaxInt64), int64(-1000), int64(500), int64(880),
		int64(0), int64(65535), int64(-1000), int64(500), int64(880),
	}
	desc := Dict{"W": wArr, "W2": w2Arr}
	dict := Dict{"DescendantFonts": Array{desc}}
	r := &Reader{}
	fi.loadCIDWidths(r, dict)
	if len(fi.widths) > 65536 {
		t.Errorf("widths exceeded cap: %d > 65536", len(fi.widths))
	}
	if fi.widths[0] != 600 || fi.widths[65535] != 600 {
		t.Errorf("first valid /W range not preserved: [0]=%v [65535]=%v", fi.widths[0], fi.widths[65535])
	}
	// /W already filled the 65536 budget so /W2 shouldn't allocate past the shared cap.
	if len(fi.widths)+len(fi.w2) > 65536 {
		t.Errorf("combined /W + /W2 exceeded budget: %d", len(fi.widths)+len(fi.w2))
	}
}

// ---------------------------------------------------------------------------
// [60] ttfFont.parseCmap14 amplification cap
// ---------------------------------------------------------------------------

func TestAudit60_Cmap14Budget(t *testing.T) {
	// 500 distinct variation selectors all aliasing a single 500-entry NonDefaultUVS table
	// (250,000 total pairs if uncapped).
	const nVS = 500
	const nUVS = 500
	var buf bytes.Buffer
	putBE16(&buf, 14) // format
	// length placeholder
	putBE32(&buf, 0)
	putBE32(&buf, nVS)
	nonDefOff := uint32(10 + nVS*11)
	for i := 0; i < nVS; i++ {
		vs := uint32(0xFE00 + i)
		buf.WriteByte(byte(vs >> 16))
		buf.WriteByte(byte(vs >> 8))
		buf.WriteByte(byte(vs))
		putBE32(&buf, 0) // defaultUVSOff
		putBE32(&buf, nonDefOff)
	}
	putBE32(&buf, nUVS)
	for i := 0; i < nUVS; i++ {
		cp := uint32(0x4E00 + i)
		buf.WriteByte(byte(cp >> 16))
		buf.WriteByte(byte(cp >> 8))
		buf.WriteByte(byte(cp))
		putBE16(&buf, uint16(1+(i%10)))
	}
	raw := buf.Bytes()
	binary.BigEndian.PutUint32(raw[2:], uint32(len(raw)))

	tf := &ttfFont{numGlyphs: 20}
	tf.parseCmap14(raw)
	if len(tf.varCmap) > maxVarCmapEntries {
		t.Errorf("parseCmap14 exceeded cap: len=%d > %d", len(tf.varCmap), maxVarCmapEntries)
	}
	if len(tf.varCmap) == 0 {
		t.Error("parseCmap14 populated 0 valid entries")
	}
}

// ---------------------------------------------------------------------------
// [61] colorBitmap PNG decompression bomb guard and bitmap cache
// ---------------------------------------------------------------------------

func TestAudit61_ColorBitmapPNGGuardAndCache(t *testing.T) {
	// 1. Valid 4x4 PNG should decode and hit the cache on the second lookup.
	smallImg := image.NewRGBA(image.Rect(0, 0, 4, 4))
	smallImg.SetRGBA(1, 1, color.RGBA{R: 220, G: 30, B: 30, A: 255})
	var smallPNG bytes.Buffer
	if err := png.Encode(&smallPNG, smallImg); err != nil {
		t.Fatal(err)
	}
	// Build minimal sbix table with 1 strike (ppem=32), 2 glyphs (gid 1 = smallPNG).
	buildSbix := func(pngPayload []byte) []byte {
		var sbix bytes.Buffer
		putBE16(&sbix, 1) // version
		putBE16(&sbix, 1) // flags
		putBE32(&sbix, 1) // numStrikes
		putBE32(&sbix, 12)
		// Strike at offset 12: ppem(2) + ppi(2) + 3*uint32 glyph offsets (numGlyphs=2)
		putBE16(&sbix, 32)
		putBE16(&sbix, 72)
		g0Off := uint32(4 + 3*4)
		g1Off := g0Off
		g2Off := g1Off + 8 + uint32(len(pngPayload))
		putBE32(&sbix, g0Off)
		putBE32(&sbix, g1Off)
		putBE32(&sbix, g2Off)
		// Glyph 1 header: originX(2), originY(2), "png "
		putBE16(&sbix, 0)
		putBE16(&sbix, 0)
		sbix.WriteString("png ")
		sbix.Write(pngPayload)
		return sbix.Bytes()
	}

	tf := &ttfFont{
		numGlyphs:   2,
		tables:      map[string][]byte{"sbix": buildSbix(smallPNG.Bytes())},
		bitmapCache: &colorBitmapCache{},
	}
	img1, ok1 := tf.colorBitmap(1)
	if !ok1 || img1 == nil {
		t.Fatalf("valid sbix PNG failed to decode")
	}
	img2, ok2 := tf.colorBitmap(1)
	if !ok2 || img2 != img1 {
		t.Errorf("second colorBitmap call did not return cached image pointer")
	}

	// 2. Oversized 4096x4096 PNG header (valid signature + IHDR chunk) must be rejected
	// by png.DecodeConfig before allocating pixel buffers.
	var bombPNG bytes.Buffer
	bombPNG.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	// IHDR chunk (13 bytes): width=4096, height=4096, bitDepth=8, colorType=6 (RGBA)
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], 4096)
	binary.BigEndian.PutUint32(ihdr[4:], 4096)
	ihdr[8] = 8
	ihdr[9] = 6
	putBE32(&bombPNG, 13)
	bombPNG.WriteString("IHDR")
	bombPNG.Write(ihdr)
	putBE32(&bombPNG, 0x00000000) // crc (DecodeConfig checks width/height right after reading IHDR; use real CRC via png chunk)

	// Encode a real 1x1 PNG and patch IHDR dimensions + CRC32 cleanly so DecodeConfig parses it without error.
	patched := append([]byte(nil), smallPNG.Bytes()...)
	binary.BigEndian.PutUint32(patched[16:20], 4096)
	binary.BigEndian.PutUint32(patched[20:24], 4096)
	// Recompute IEEE CRC32 over "IHDR"+data (bytes 12..29)
	crc := uint32(0xFFFFFFFF)
	for _, b := range patched[12:29] {
		crc ^= uint32(b)
		for k := 0; k < 8; k++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0xEDB88320
			} else {
				crc >>= 1
			}
		}
	}
	binary.BigEndian.PutUint32(patched[29:33], ^crc)

	if img, ok := decodeSafeColorPNG(patched); ok || img != nil {
		t.Errorf("decodeSafeColorPNG accepted 4096x4096 bomb PNG!")
	}
	tfBomb := &ttfFont{
		numGlyphs:   2,
		tables:      map[string][]byte{"sbix": buildSbix(patched)},
		bitmapCache: &colorBitmapCache{},
	}
	if img, ok := tfBomb.colorBitmap(1); ok || img != nil {
		t.Errorf("colorBitmap accepted 4096x4096 bomb PNG")
	}
}

// ---------------------------------------------------------------------------
// [62] CBLC aliased BitmapSize subtable arrays deduplication & binary search
// ---------------------------------------------------------------------------

func TestAudit62_CBLCAliasedStrikesIndex(t *testing.T) {
	// Build a valid 2x2 PNG in CBDT and 128 CBLC strikes all aliasing the same IndexSubTableArray.
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.SetRGBA(0, 0, color.RGBA{R: 10, G: 200, B: 50, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}

	var cbdt bytes.Buffer
	putBE32(&cbdt, 0x00030000) // version 3.0
	glyphDataOff := uint32(cbdt.Len())
	// Format 17: 5-byte smallGlyphMetrics + uint32 dataLen + PNG bytes
	cbdt.Write([]byte{2, 2, 0, 2, 2})
	putBE32(&cbdt, uint32(pngBuf.Len()))
	cbdt.Write(pngBuf.Bytes())

	const nStrikes = 128
	const nSub = 64
	arrOff := uint32(8 + nStrikes*48)
	var cblc bytes.Buffer
	putBE32(&cblc, 0x00030000)
	putBE32(&cblc, nStrikes)
	for i := 0; i < nStrikes; i++ {
		rec := make([]byte, 48)
		binary.BigEndian.PutUint32(rec[0:], arrOff)
		binary.BigEndian.PutUint32(rec[8:], nSub)
		rec[44] = byte(16 + (i % 64)) // ppemX
		cblc.Write(rec)
	}
	// IndexSubTableArray: nSub entries, each covering glyph i+1..i+1, pointing to a single shared subtable.
	subRelOff := uint32(nSub * 8)
	for i := 0; i < nSub; i++ {
		putBE16(&cblc, uint16(i+1))
		putBE16(&cblc, uint16(i+1))
		putBE32(&cblc, subRelOff)
	}
	// Shared Format 1 IndexSubTable pointing to glyphDataOff in CBDT.
	putBE16(&cblc, 1)  // indexFormat = 1
	putBE16(&cblc, 17) // imageFormat = 17
	putBE32(&cblc, glyphDataOff)
	putBE32(&cblc, 0)
	putBE32(&cblc, uint32(cbdt.Len())-glyphDataOff)

	tf := &ttfFont{
		numGlyphs: 100,
		tables:    map[string][]byte{"CBLC": cblc.Bytes(), "CBDT": cbdt.Bytes()},
	}
	tf.cblcIndex = parseCBLCIndex(tf.tables["CBLC"])
	if tf.cblcIndex == nil || len(tf.cblcIndex.strikes) != 1 {
		t.Fatalf("expected 128 aliased CBLC strikes to deduplicate to 1, got %+v", tf.cblcIndex)
	}
	if tf.cblcIndex.strikes[0].ppem != 79 {
		t.Errorf("deduplicated strike ppem = %d, want max 79", tf.cblcIndex.strikes[0].ppem)
	}
	gotPNG, ok := tf.cbdtPNG(32)
	if !ok || !bytes.Equal(gotPNG, pngBuf.Bytes()) {
		t.Errorf("cbdtPNG(32) failed: ok=%v len=%d want=%d", ok, len(gotPNG), pngBuf.Len())
	}
	if _, ok := tf.cbdtPNG(99); ok {
		t.Errorf("cbdtPNG(99) unexpectedly succeeded for uncovered glyph")
	}
}

// ---------------------------------------------------------------------------
// [63] parseItemVarStore zero-copy & aliased regIdxCount==0 DoS
// ---------------------------------------------------------------------------

func TestAudit63_ItemVarStoreZeroCopyAndCache(t *testing.T) {
	// 1. Aliased dataCount=2000 subtables with itemCount=65535 and regIdxCount=0.
	const dataCount = 2000
	var bomb bytes.Buffer
	regListOff := uint32(8 + dataCount*4)
	subOff := regListOff + 4
	putBE16(&bomb, 1) // format
	putBE32(&bomb, regListOff)
	putBE16(&bomb, dataCount)
	for i := 0; i < dataCount; i++ {
		putBE32(&bomb, subOff)
	}
	// Empty region list (axisCount=1, regionCount=0)
	putBE16(&bomb, 1)
	putBE16(&bomb, 0)
	// Shared empty-reg ItemVariationData: itemCount=65535, wordDeltaCount=0, regIdxCount=0
	putBE16(&bomb, 65535)
	putBE16(&bomb, 0)
	putBE16(&bomb, 0)

	vsBomb := parseItemVarStore(bomb.Bytes(), 0)
	if vsBomb == nil {
		t.Fatal("parseItemVarStore returned nil on valid empty-reg store")
	}
	if len(vsBomb.data) != dataCount {
		t.Fatalf("len(data) = %d, want %d", len(vsBomb.data), dataCount)
	}
	for i, d := range vsBomb.data {
		if d.rows != nil {
			t.Fatalf("subtable %d allocated eager rows slice!", i)
		}
	}

	// 2. Real ItemVariationStore with 1 region (peak=1.0) and 3 items: deltas [100, -50, 200].
	var real bytes.Buffer
	putBE16(&real, 1)  // format
	putBE32(&real, 12) // regListOff
	putBE16(&real, 1)  // dataCount=1
	putBE32(&real, 22) // dataOff=22
	// RegionList at 12 (10 bytes): axisCount=1, regionCount=1, [0, 1.0, 1.0]
	putBE16(&real, 1)
	putBE16(&real, 1)
	putBE16(&real, 0)
	putBE16(&real, 16384) // 1.0 in F2Dot14
	putBE16(&real, 16384)
	// ItemVariationData at 22: itemCount=3, shortDeltaCount=1, regIdxCount=1, regIdx=[0], deltas=[100, -50, 200]
	putBE16(&real, 3)
	putBE16(&real, 1)
	putBE16(&real, 1)
	putBE16(&real, 0)
	putBE16(&real, 100)
	putBE16(&real, u16s(-50))
	putBE16(&real, 200)

	vs := parseItemVarStore(real.Bytes(), 0)
	if vs == nil {
		t.Fatal("parseItemVarStore returned nil on real store")
	}
	if vs.data[0].rows != nil {
		t.Error("parseItemVarStore should remain zero-copy (rows == nil)")
	}
	coords := []float64{0.5} // scalar = 0.5
	if got := vs.evalDelta(0, 0, coords); math.Abs(got-50) > 1e-6 {
		t.Errorf("evalDelta(0,0,0.5) = %v, want 50", got)
	}
	if got := vs.evalDelta(0, 1, coords); math.Abs(got-(-25)) > 1e-6 {
		t.Errorf("evalDelta(0,1,0.5) = %v, want -25", got)
	}
	if got := vs.evalDelta(0, 2, coords); math.Abs(got-100) > 1e-6 {
		t.Errorf("evalDelta(0,2,0.5) = %v, want 100", got)
	}
}

// ---------------------------------------------------------------------------
// [64] parseCmap0 and parseCmap6 numGlyphs bounds check
// ---------------------------------------------------------------------------

func TestAudit64_Cmap0And6NumGlyphsBounds(t *testing.T) {
	// Format 0 cmap mapping 'A' -> 200, 'B' -> 2 in a 5-glyph font.
	var cmap0 bytes.Buffer
	putBE16(&cmap0, 0) // version
	putBE16(&cmap0, 1) // numTables
	putBE16(&cmap0, 1) // platform 1 (Mac)
	putBE16(&cmap0, 0) // encoding 0
	putBE32(&cmap0, 12)
	sub0 := make([]byte, 262)
	binary.BigEndian.PutUint16(sub0[0:], 0)
	binary.BigEndian.PutUint16(sub0[2:], 262)
	sub0[6+'A'] = 200 // OOB (>= 5)
	sub0[6+'B'] = 2   // valid (< 5)
	cmap0.Write(sub0)

	f0, err := ParseFont(buildSyntheticTTF(5, cmap0.Bytes()))
	if err != nil {
		t.Fatalf("ParseFont(cmap0): %v", err)
	}
	if f0.ttf.cmap['A'] != 0 {
		t.Errorf("cmap0 kept OOB GID for 'A': got %d, want 0", f0.ttf.cmap['A'])
	}
	if f0.ttf.cmap['B'] != 2 {
		t.Errorf("cmap0 dropped valid GID for 'B': got %d, want 2", f0.ttf.cmap['B'])
	}
	_ = f0.TextWidth("AB", 12)
	doc0 := New()
	p0 := doc0.AddPage()
	p0.SetFont(f0, 12)
	p0.Text(72, 700, "AB")
	_ = docBytes(t, doc0)

	// Format 6 cmap mapping 'A' -> 999, 'B' -> 3 in a 5-glyph font.
	var cmap6 bytes.Buffer
	putBE16(&cmap6, 0)
	putBE16(&cmap6, 1)
	putBE16(&cmap6, 3) // platform 3 (Windows)
	putBE16(&cmap6, 1) // encoding 1 (BMP)
	putBE32(&cmap6, 12)
	putBE16(&cmap6, 6)   // format 6
	putBE16(&cmap6, 14)  // length
	putBE16(&cmap6, 0)   // language
	putBE16(&cmap6, 'A') // firstCode
	putBE16(&cmap6, 2)   // entryCount
	putBE16(&cmap6, 999) // 'A' -> OOB
	putBE16(&cmap6, 3)   // 'B' -> valid

	f6, err := ParseFont(buildSyntheticTTF(5, cmap6.Bytes()))
	if err != nil {
		t.Fatalf("ParseFont(cmap6): %v", err)
	}
	if f6.ttf.cmap['A'] != 0 {
		t.Errorf("cmap6 kept OOB GID for 'A': got %d, want 0", f6.ttf.cmap['A'])
	}
	if f6.ttf.cmap['B'] != 3 {
		t.Errorf("cmap6 dropped valid GID for 'B': got %d, want 3", f6.ttf.cmap['B'])
	}
	_ = f6.TextWidth("AB", 12)
	doc6 := New()
	p6 := doc6.AddPage()
	p6.SetFont(f6, 12)
	p6.Text(72, 700, "AB")
	_ = docBytes(t, doc6)
}

// ---------------------------------------------------------------------------
// [65] gvar IUP (Interpolation of Untouched Points)
// ---------------------------------------------------------------------------

func TestAudit65_GvarIUPInterpolation(t *testing.T) {
	// Rectangle contour: (0,0), (100,0), (100,200), (0,200).
	// Touch only point 0 (dx=0, dy=0) and point 2 (dx=50, dy=100).
	// IUP must infer point 1 -> (dx=50, dy=0) and point 3 -> (dx=0, dy=100).
	origX := []float64{0, 100, 100, 0}
	origY := []float64{0, 0, 200, 200}
	dx := []float64{0, 0, 50, 0}
	dy := []float64{0, 0, 100, 0}
	touched := []bool{true, false, true, false}
	gvarIUPContourAxis(origX, dx, touched, 0, 3)
	gvarIUPContourAxis(origY, dy, touched, 0, 3)
	if math.Abs(dx[1]-50) > 1e-6 || math.Abs(dy[1]-0) > 1e-6 {
		t.Errorf("IUP pt1 = (%v,%v), want (50,0)", dx[1], dy[1])
	}
	if math.Abs(dx[3]-0) > 1e-6 || math.Abs(dy[3]-100) > 1e-6 {
		t.Errorf("IUP pt3 = (%v,%v), want (0,100)", dx[3], dy[3])
	}

	// Single touched point -> rigid shift for all points in the contour.
	dx1 := []float64{0, 25, 0, 0}
	dy1 := []float64{0, -10, 0, 0}
	touched1 := []bool{false, true, false, false}
	gvarIUPContourAxis(origX, dx1, touched1, 0, 3)
	gvarIUPContourAxis(origY, dy1, touched1, 0, 3)
	for i := 0; i < 4; i++ {
		if math.Abs(dx1[i]-25) > 1e-6 || math.Abs(dy1[i]-(-10)) > 1e-6 {
			t.Errorf("single-point IUP pt%d = (%v,%v), want (25,-10)", i, dx1[i], dy1[i])
		}
	}

	// Midpoint linear interpolation + outside-range clamping.
	lineX := []float64{0, 50, 100, 150}
	dxL := []float64{0, 0, 40, 0}
	tL := []bool{true, false, true, false}
	gvarIUPContourAxis(lineX, dxL, tL, 0, 3)
	if math.Abs(dxL[1]-20) > 1e-6 {
		t.Errorf("IUP midpoint dx = %v, want 20", dxL[1])
	}
	if math.Abs(dxL[3]-40) > 1e-6 {
		t.Errorf("IUP clamped dx = %v, want 40", dxL[3])
	}
}

// ---------------------------------------------------------------------------
// [66] Chained Font.WithVariations must not double-apply or leak metrics
// ---------------------------------------------------------------------------

func TestAudit66_ChainedWithVariations(t *testing.T) {
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	gidA := baseFont.ttf.cmap['A']
	if gidA == 0 {
		t.Skip("system font missing A")
	}

	// Build fvar (1 axis wght: 400..900, default 400), HVAR (+200 at peak 900 on gidA),
	// and MVAR (hasc +100 at peak 900, hdsc -40 at peak 900).
	var fvar bytes.Buffer
	putBE16(&fvar, 1)  // major
	putBE16(&fvar, 0)  // minor
	putBE16(&fvar, 16) // axesArrayOffset
	putBE16(&fvar, 2)  // reserved
	putBE16(&fvar, 1)  // axisCount
	putBE16(&fvar, 20) // axisSize
	putBE16(&fvar, 0)  // instanceCount
	putBE16(&fvar, 0)  // instanceSize
	fvar.WriteString("wght")
	putBE32(&fvar, 400<<16) // min
	putBE32(&fvar, 400<<16) // default
	putBE32(&fvar, 900<<16) // max
	putBE16(&fvar, 0)       // flags
	putBE16(&fvar, 256)     // nameID

	// Build HVAR with DeltaSetIndexMap (0) -> itemCount = numGlyphs, delta = +200 for gidA.
	var ivs bytes.Buffer
	putBE16(&ivs, 1)  // format
	putBE32(&ivs, 12) // regListOff
	putBE16(&ivs, 1)  // dataCount
	putBE32(&ivs, 22) // dataOff
	putBE16(&ivs, 1)  // axisCount
	putBE16(&ivs, 1)  // regionCount
	putBE16(&ivs, 0)
	putBE16(&ivs, 16384) // peak = 1.0
	putBE16(&ivs, 16384)
	nG := baseFont.ttf.numGlyphs
	putBE16(&ivs, uint16(nG))
	putBE16(&ivs, 1) // shortDeltaCount
	putBE16(&ivs, 1) // regIdxCount
	putBE16(&ivs, 0) // regIdx[0]
	for g := 0; g < nG; g++ {
		if uint16(g) == gidA {
			putBE16(&ivs, 200)
		} else {
			putBE16(&ivs, 0)
		}
	}
	var hvar bytes.Buffer
	putBE16(&hvar, 1)  // major
	putBE16(&hvar, 0)  // minor
	putBE32(&hvar, 20) // itemVarStoreOffset
	putBE32(&hvar, 0)  // advanceWidthMappingOffset (direct gid)
	putBE32(&hvar, 0)
	putBE32(&hvar, 0)
	hvar.Write(ivs.Bytes())

	// Build MVAR with 2 records: hasc -> item 0 (+100), hdsc -> item 1 (-40).
	var mvarIVS bytes.Buffer
	putBE16(&mvarIVS, 1)
	putBE32(&mvarIVS, 12)
	putBE16(&mvarIVS, 1)
	putBE32(&mvarIVS, 22)
	putBE16(&mvarIVS, 1)
	putBE16(&mvarIVS, 1)
	putBE16(&mvarIVS, 0)
	putBE16(&mvarIVS, 16384)
	putBE16(&mvarIVS, 16384)
	putBE16(&mvarIVS, 2) // 2 items
	putBE16(&mvarIVS, 1)
	putBE16(&mvarIVS, 1)
	putBE16(&mvarIVS, 0)
	putBE16(&mvarIVS, 100)
	putBE16(&mvarIVS, u16s(-40))

	var mvar bytes.Buffer
	putBE16(&mvar, 1)
	putBE16(&mvar, 0)
	putBE16(&mvar, 0)
	putBE16(&mvar, 8) // valueRecordSize
	putBE16(&mvar, 2) // valueRecordCount
	putBE16(&mvar, 28)
	mvar.WriteString("hasc")
	putBE16(&mvar, 0)
	putBE16(&mvar, 0)
	mvar.WriteString("hdsc")
	putBE16(&mvar, 0)
	putBE16(&mvar, 1)
	mvar.Write(mvarIVS.Bytes())

	ttfVar := *baseFont.ttf
	ttfVar.tables = make(map[string][]byte, len(baseFont.ttf.tables)+3)
	for k, v := range baseFont.ttf.tables {
		ttfVar.tables[k] = v
	}
	ttfVar.tables["fvar"] = fvar.Bytes()
	ttfVar.tables["HVAR"] = hvar.Bytes()
	ttfVar.tables["MVAR"] = mvar.Bytes()
	ttfVar.advances = append([]uint16(nil), baseFont.ttf.advances...)
	ttfVar.parseVariationAndColorTables()

	vf := *baseFont
	vf.ttf = &ttfVar

	baseAdv := int(ttfVar.advances[gidA])
	baseAsc := ttfVar.ascent
	baseDesc := ttfVar.descent

	bold := vf.WithVariations(map[string]float64{"wght": 650})     // norm = 0.5 -> +100 adv, +50 asc, -20 desc
	black := bold.WithVariations(map[string]float64{"wght": 900})  // norm = 1.0 -> +200 adv, +100 asc, -40 desc
	reset := black.WithVariations(map[string]float64{"wght": 400}) // norm = 0.0 -> base

	if got := int(bold.ttf.advances[gidA]); got != baseAdv+100 {
		t.Errorf("bold advance = %d, want %d", got, baseAdv+100)
	}
	if got := int(black.ttf.advances[gidA]); got != baseAdv+200 {
		t.Errorf("chained black advance = %d, want %d (double-applied?)", got, baseAdv+200)
	}
	if got := int(reset.ttf.advances[gidA]); got != baseAdv {
		t.Errorf("chained reset advance = %d, want %d", got, baseAdv)
	}
	if black.ttf.ascent != baseAsc+100 || black.ttf.descent != baseDesc-40 {
		t.Errorf("chained black MVAR = (%d,%d), want (%d,%d)", black.ttf.ascent, black.ttf.descent, baseAsc+100, baseDesc-40)
	}
	if reset.ttf.ascent != baseAsc || reset.ttf.descent != baseDesc {
		t.Errorf("chained reset MVAR = (%d,%d), want (%d,%d)", reset.ttf.ascent, reset.ttf.descent, baseAsc, baseDesc)
	}
}

// ---------------------------------------------------------------------------
// [67] COLR v1 PaintVarLinearGradient 10-byte stride & Scale/Rotate/Skew under PaintGlyph
// ---------------------------------------------------------------------------

func TestAudit67_COLRv1VarStopsAndGlyphTransforms(t *testing.T) {
	// CPAL with 2 colors: idx 0 = Red, idx 1 = Blue.
	var cpal bytes.Buffer
	putBE16(&cpal, 0)  // version
	putBE16(&cpal, 2)  // numPaletteEntries
	putBE16(&cpal, 1)  // numPalettes
	putBE16(&cpal, 2)  // numColorRecords
	putBE32(&cpal, 14) // offsetFirstColorRecord
	putBE16(&cpal, 0)  // colorRecordIndex[0]
	// BGRA order:
	cpal.Write([]byte{0, 0, 255, 255}) // idx 0: Red
	cpal.Write([]byte{255, 0, 0, 255}) // idx 1: Blue

	// Build COLR v1 with 2 BaseGlyphs:
	//   gid 1 -> PaintGlyph(gid=2) -> PaintVarLinearGradient (fmt 5) with 2 unsorted 10-byte VarColorStops
	//   gid 2 -> PaintGlyph(gid=2) -> PaintScaleUniform (fmt 20, scale=2.0) -> PaintSolid(idx 0)
	var p1 bytes.Buffer
	// PaintGlyph (fmt 10): 1 + 3 (paintOff=6) + 2 (gid=2) = 6 bytes
	p1.WriteByte(10)
	p1.Write([]byte{0, 0, 6})
	putBE16(&p1, 2)
	// PaintVarLinearGradient (fmt 5) at offset 6:
	// 1(fmt) + 3(colorLineOff=20) + 6*2(x0,y0,x1,y1,x2,y2) + 4(varIdxBase) = 20 bytes
	p1.WriteByte(5)
	p1.Write([]byte{0, 0, 20})
	putBE16(&p1, 0)
	putBE16(&p1, 0)
	putBE16(&p1, 1000)
	putBE16(&p1, 0)
	putBE16(&p1, 0)
	putBE16(&p1, 1000)
	putBE32(&p1, 0) // varIndexBase
	// VarColorLine at offset 26 (20 bytes after PaintVarLinearGradient):
	// extend(1)=0, numStops(2)=2, two 10-byte VarColorStops (unsorted: stop 1.0 then stop 0.0)
	p1.WriteByte(0)
	putBE16(&p1, 2)
	// Stop 0: offset=1.0 (16384), paletteIndex=1 (Blue), alpha=1.0 (16384), varIdxBase=0
	putBE16(&p1, 16384)
	putBE16(&p1, 1)
	putBE16(&p1, 16384)
	putBE32(&p1, 0)
	// Stop 1: offset=0.0 (0), paletteIndex=0 (Red), alpha=1.0 (16384), varIdxBase=0
	putBE16(&p1, 0)
	putBE16(&p1, 0)
	putBE16(&p1, 16384)
	putBE32(&p1, 0)

	var p2 bytes.Buffer
	// PaintGlyph (fmt 10): 6 bytes -> PaintScaleUniform (fmt 20)
	p2.WriteByte(10)
	p2.Write([]byte{0, 0, 6})
	putBE16(&p2, 2)
	// PaintScaleUniform (fmt 20): 1(fmt) + 3(paintOff=6) + 2(scale=2.0 in F2Dot14 -> 32768? use 1.5 = 24576 -> int16(24576)!)
	// Note F2Dot14 max positive is ~1.9999 (32767); use 0.5 = 8192.
	p2.WriteByte(20)
	p2.Write([]byte{0, 0, 6})
	putBE16(&p2, 8192) // 0.5
	// PaintSolid (fmt 2): 1(fmt) + 2(paletteIndex=0) + 2(alpha=1.0)
	p2.WriteByte(2)
	putBE16(&p2, 0)
	putBE16(&p2, 16384)

	var colr bytes.Buffer
	putBE16(&colr, 1) // version 1
	putBE16(&colr, 0) // v0 numBaseGlyphRecords
	putBE32(&colr, 0) // v0 baseGlyphRecordsOffset
	putBE32(&colr, 0) // v0 layerRecordsOffset
	putBE16(&colr, 0) // v0 numLayerRecords
	baseListOff := uint32(34)
	putBE32(&colr, baseListOff)
	putBE32(&colr, 0) // layerListOffset
	putBE32(&colr, 0) // clipListOffset
	putBE32(&colr, 0) // varIndexMapOffset
	putBE32(&colr, 0) // itemVarStoreOffset
	// BaseGlyphList at offset 34: numRecords=2, 2*6=12 bytes, then p1, p2
	putBE32(&colr, 2)
	p1Off := uint32(4 + 12)
	p2Off := p1Off + uint32(p1.Len())
	putBE16(&colr, 1)
	putBE32(&colr, p1Off)
	putBE16(&colr, 2)
	putBE32(&colr, p2Off)
	colr.Write(p1.Bytes())
	colr.Write(p2.Bytes())

	tf := &ttfFont{
		numGlyphs: 5,
		tables:    map[string][]byte{"COLR": colr.Bytes(), "CPAL": cpal.Bytes()},
	}
	tf.parseCPALCOLR()

	cmds1 := tf.evalColrV1(1, [3]float64{0, 0, 0}, 1)
	if len(cmds1) != 1 || cmds1[0].kind != colrPaintLinearGrad || len(cmds1[0].stops) != 2 {
		t.Fatalf("PaintVarLinearGradient evalColrV1(1) = %+v", cmds1)
	}
	// Stops must be sorted (0.0 Red first, 1.0 Blue second) and properly parsed with 10-byte stride!
	if cmds1[0].stops[0].pos != 0 || cmds1[0].stops[0].rgb[0] < 0.9 ||
		cmds1[0].stops[1].pos != 1 || cmds1[0].stops[1].rgb[2] < 0.9 {
		t.Errorf("VarColorStop 10-byte stride/sorting failed: stops = %+v", cmds1[0].stops)
	}

	cmds2 := tf.evalColrV1(2, [3]float64{0, 0, 0}, 1)
	if len(cmds2) != 1 || cmds2[0].kind != colrPaintSolid {
		t.Fatalf("PaintGlyph->PaintScaleUniform evalColrV1(2) = %+v", cmds2)
	}
	if math.Abs(cmds2[0].paintMat[0]-0.5) > 1e-3 || math.Abs(cmds2[0].paintMat[3]-0.5) > 1e-3 {
		t.Errorf("PaintScaleUniform under PaintGlyph dropped transform: paintMat=%v", cmds2[0].paintMat)
	}
}

// ---------------------------------------------------------------------------
// [68] fontInfo.codeBytes variable-length CID CMap encoding
// ---------------------------------------------------------------------------

func TestAudit68_FontInfoCodeBytesVarLen(t *testing.T) {
	// 1. 90ms-RKSJ-H: single-byte ASCII/half-width, double-byte Shift-JIS.
	specSJIS, ok := lookupPredefinedCMap("90ms-RKSJ-H")
	if !ok {
		t.Fatal("lookupPredefinedCMap(90ms-RKSJ-H) failed")
	}
	fiSJIS := &fontInfo{
		cid:     true,
		cmap:    specSJIS,
		widths:  map[uint32]float64{0x20: 250, 0x41: 600, 0x82A0: 1000},
		encode:  make(map[rune][]byte),
		decoder: &fontDecoder{toUnicode: map[uint32]string{0x41: "A", 0x20: " ", 0x82A0: "あ"}},
	}
	if b := fiSJIS.codeBytes(0x20); !bytes.Equal(b, []byte{0x20}) {
		t.Errorf("90ms-RKSJ-H codeBytes(0x20) = %X, want 20", b)
	}
	if b := fiSJIS.codeBytes(0x82A0); !bytes.Equal(b, []byte{0x82, 0xA0}) {
		t.Errorf("90ms-RKSJ-H codeBytes(0x82A0) = %X, want 82A0", b)
	}
	if sw, ok := fiSJIS.spaceWidth1000(); !ok || sw != 250 {
		t.Errorf("90ms-RKSJ-H spaceWidth1000 = (%v, %v), want (250, true)", sw, ok)
	}
	if enc, err := fiSJIS.encodeText("A あ"); err != nil || !bytes.Equal(enc, []byte{0x41, 0x20, 0x82, 0xA0}) {
		t.Errorf("90ms-RKSJ-H encodeText = (%X, %v), want 412082A0", enc, err)
	}

	// 2. Custom 3-byte codespacerange CMap.
	customSpec := &cmapSpec{
		codeRanges: []cmapCodeRange{
			{nbytes: 3, loBytes: [4]byte{0x01, 0x00, 0x00}, hiBytes: [4]byte{0x01, 0xFF, 0xFF}},
		},
	}
	fiCustom := &fontInfo{cid: true, cmap: customSpec}
	if b := fiCustom.codeBytes(0x010203); !bytes.Equal(b, []byte{0x01, 0x02, 0x03}) {
		t.Errorf("custom 3-byte codeBytes(0x010203) = %X, want 010203", b)
	}
}

// ---------------------------------------------------------------------------
// [69] glyphFont.gid respects explicit PDF /Encoding on symbolic bare CFF fonts
// ---------------------------------------------------------------------------

func TestAudit69_SymbolicCFFExplicitEncoding(t *testing.T) {
	// Bare CFF simple font with Symbolic flag (4) AND explicit /Encoding /WinAnsiEncoding.
	// WinAnsi 0x80 is '€' ("Euro"), which is NOT in CFF's built-in StandardEncoding.
	var enc [256]rune
	enc[0x41] = 'A'
	enc[0x80] = '€'
	gf := &glyphFont{
		cff:       &cffOutlines{},
		cffGlyphs: map[string]uint16{"Euro": 2, "A": 1},
		cffRunes:  map[rune]uint16{'€': 2, 'A': 1},
		cffCodes:  map[int]string{0x41: "A"}, // built-in CFF encoding lacks 0x80
		symbolic:  true,
		baseNamed: true,
		encoding:  &enc,
	}
	if gid, ok := gf.gid(0x80); !ok || gid != 2 {
		t.Errorf("symbolic bare CFF with /Encoding /WinAnsiEncoding: gid(0x80) = (%d, %v), want (2, true)", gid, ok)
	}
}

// ---------------------------------------------------------------------------
// [70] subsetCFFProgram writes varied hmtx for CFF2 and preserves colour tables
// ---------------------------------------------------------------------------

func TestAudit70_SubsetCFFProgramHmtxAndColor(t *testing.T) {
	// Helper: build a minimal valid CFF1 binary with 3 glyphs (.notdef, A, layer).
	buildSimpleCFF1 := func() []byte {
		header := []byte{1, 0, 4, 4}
		nameIdx := buildCFFIndex([][]byte{[]byte("TestCFF")})
		strIdx := buildCFFIndex(nil)
		gsubrIdx := buildCFFIndex(nil)
		// 3 simple square charstrings (gid 0, 1, 2): rmoveto 100 100, hlineto 50, vlineto 50, endchar
		sq := encodeType2Outline(&glyphOutline{contours: []glyphContour{{pts: []glyphPoint{
			{x: 0, y: 0, on: true}, {x: 100, y: 0, on: true}, {x: 100, y: 100, on: true},
		}}}})
		csIdx := buildCFFIndex([][]byte{{14}, sq, sq})
		// Charset fmt 0: gid 1 -> SID 34 ('A'), gid 2 -> SID 35 ('B')
		charset := []byte{0, 0, 34, 0, 35}
		privDict := []byte{139, 20, 139, 21}
		encInt32 := func(v int) []byte {
			return []byte{29, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
		}
		buildTop := func(chOff, csOff, prOff int) []byte {
			var d []byte
			d = append(d, encInt32(chOff)...)
			d = append(d, 15)
			d = append(d, encInt32(csOff)...)
			d = append(d, 17)
			d = append(d, encInt32(len(privDict))...)
			d = append(d, encInt32(prOff)...)
			d = append(d, 18)
			return buildCFFIndex([][]byte{d})
		}
		topIdx := buildTop(0, 0, 0)
		base := len(header) + len(nameIdx) + len(topIdx) + len(strIdx) + len(gsubrIdx)
		chOff := base
		csOff := chOff + len(charset)
		prOff := csOff + len(csIdx)
		topIdx = buildTop(chOff, csOff, prOff)
		var out []byte
		out = append(out, header...)
		out = append(out, nameIdx...)
		out = append(out, topIdx...)
		out = append(out, strIdx...)
		out = append(out, gsubrIdx...)
		out = append(out, charset...)
		out = append(out, csIdx...)
		out = append(out, privDict...)
		return out
	}

	// Build minimal COLR v0 + CPAL referencing layer gid 2 from base gid 1.
	var cpal bytes.Buffer
	putBE16(&cpal, 0)
	putBE16(&cpal, 1)
	putBE16(&cpal, 1)
	putBE16(&cpal, 1)
	putBE32(&cpal, 14)
	putBE16(&cpal, 0)
	cpal.Write([]byte{0, 0, 255, 255})

	var colr bytes.Buffer
	putBE16(&colr, 0)  // v0
	putBE16(&colr, 1)  // 1 base glyph
	putBE32(&colr, 14) // baseGlyphRecordsOffset
	putBE32(&colr, 20) // layerRecordsOffset
	putBE16(&colr, 1)  // 1 layer record
	putBE16(&colr, 1)  // base gid = 1
	putBE16(&colr, 0)  // firstLayer = 0
	putBE16(&colr, 1)  // numLayers = 1
	putBE16(&colr, 2)  // layer gid = 2!
	putBE16(&colr, 0)  // paletteIdx = 0

	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head[0:], 0x00010000)
	binary.BigEndian.PutUint16(head[18:], 1000)
	maxp := make([]byte, 6)
	binary.BigEndian.PutUint32(maxp[0:], 0x00005000)
	binary.BigEndian.PutUint16(maxp[4:], 3)
	hhea := make([]byte, 36)
	binary.BigEndian.PutUint32(hhea[0:], 0x00010000)
	binary.BigEndian.PutUint16(hhea[4:], 800)
	binary.BigEndian.PutUint16(hhea[6:], u16s(-200))
	binary.BigEndian.PutUint16(hhea[34:], 3)
	hmtx := make([]byte, 12)
	binary.BigEndian.PutUint16(hmtx[0:], 500)
	binary.BigEndian.PutUint16(hmtx[4:], 500)
	binary.BigEndian.PutUint16(hmtx[8:], 500)
	// cmap format 6 mapping 'A' -> gid 1
	var cmap bytes.Buffer
	putBE16(&cmap, 0)
	putBE16(&cmap, 1)
	putBE16(&cmap, 3)
	putBE16(&cmap, 1)
	putBE32(&cmap, 12)
	putBE16(&cmap, 6)
	putBE16(&cmap, 12)
	putBE16(&cmap, 0)
	putBE16(&cmap, 'A')
	putBE16(&cmap, 1)
	putBE16(&cmap, 1)

	otf := buildMinimalSFNT(0x4F54544F, map[string][]byte{
		"CFF ": buildSimpleCFF1(),
		"COLR": colr.Bytes(),
		"CPAL": cpal.Bytes(),
		"head": head,
		"maxp": maxp,
		"hhea": hhea,
		"hmtx": hmtx,
		"cmap": cmap.Bytes(),
	})

	// 1. Colour CFF1 font: subsetting with only {0, 1} must retain COLR, CPAL, and layer gid 2!
	tf, err := parseTTF(otf)
	if err != nil {
		t.Fatalf("parseTTF(CFF1+COLR): %v", err)
	}
	sub, err := tf.subset(map[uint16]bool{0: true, 1: true})
	if err != nil {
		t.Fatalf("subset(CFF1+COLR): %v", err)
	}
	tfSub, err := parseTTF(sub)
	if err != nil {
		t.Fatalf("re-parse subset OTF: %v", err)
	}
	if tfSub.tables["COLR"] == nil || tfSub.tables["CPAL"] == nil {
		t.Errorf("subsetCFFProgram stripped COLR/CPAL tables!")
	}
	cffOut, err := parseCFFOutlines(tfSub.tables["CFF "])
	if err != nil {
		t.Fatalf("parseCFFOutlines on subset: %v", err)
	}
	if ol := cffOut.outline(2); ol == nil || len(ol.contours) == 0 {
		t.Errorf("subsetCFFProgram stripped COLR layer glyph 2 outline!")
	}

	// 2. Baked CFF2 variation: subsetCFFProgram must rebuild hmtx with updated f.advances!
	// Build a minimal valid CFF2 table so parseCFF2Outlines succeeds.
	var cff2 bytes.Buffer
	// Header: major=2, minor=0, hdrSize=5, topDictLen placeholder
	// Top DICT: CharStrings (17)
	// After Header + TopDICT: GlobalSubrs (empty 4-byte count=0), CharStrings CFF2 INDEX.
	cs2 := func(items [][]byte) []byte {
		var b bytes.Buffer
		putBE32(&b, uint32(len(items)))
		b.WriteByte(1) // offSize=1
		off := 1
		b.WriteByte(byte(off))
		for _, it := range items {
			off += len(it)
			b.WriteByte(byte(off))
		}
		for _, it := range items {
			b.Write(it)
		}
		return b.Bytes()
	}([][]byte{{}, {139, 139, 21}, {139, 139, 21}})
	topDict2 := []byte{29, 0, 0, 0, 15, 17} // csOff = 5 (hdr) + 6 (top) + 4 (gsubr) = 15
	cff2.Write([]byte{2, 0, 5, 0, byte(len(topDict2))})
	cff2.Write(topDict2)
	putBE32(&cff2, 0) // empty gsubr INDEX
	cff2.Write(cs2)

	otf2 := buildMinimalSFNT(0x4F54544F, map[string][]byte{
		"CFF2": cff2.Bytes(),
		"head": head,
		"maxp": maxp,
		"hhea": hhea,
		"hmtx": hmtx,
		"cmap": cmap.Bytes(),
	})
	tf2, err := parseTTF(otf2)
	if err != nil {
		t.Fatalf("parseTTF(CFF2): %v", err)
	}
	// Simulate active variation + HVAR updating gid 1's advance from 500 to 825.
	tf2.varData = &otVarData{varCoords: []float64{1.0}}
	tf2.advances[1] = 825
	baked, err := tf2.subset(map[uint16]bool{0: true, 1: true})
	if err != nil {
		t.Fatalf("subset(CFF2): %v", err)
	}
	tfBaked, err := parseTTF(baked)
	if err != nil {
		t.Fatalf("re-parse baked CFF2->CFF1 OTF: %v", err)
	}
	if tfBaked.advances[1] != 825 {
		t.Errorf("baked CFF2 hmtx advance[1] = %d, want 825 (stale hmtx?)", tfBaked.advances[1])
	}
}

// ---------------------------------------------------------------------------
// [71] Type 1 /Subrs and /CharStrings signed integer overflow guard
// ---------------------------------------------------------------------------

func TestAudit71_Type1SubrsCharStringsIntOverflow(t *testing.T) {
	// 1. /Subrs with math.MaxInt64 byte count must not panic.
	subrBomb := []byte("dup /Subrs 1 array dup 0 9223372036854775807 RD xxxx NP\n/CharStrings 1 dict dup begin /.notdef 1 RD x ND end\n")
	_, _ = parseType1Outlines(subrBomb, len(subrBomb), 0)

	// 2. /CharStrings with math.MaxInt64 byte count must not panic.
	csBomb := []byte("/CharStrings 1 dict dup begin /A 9223372036854775807 RD xxxx ND end\n")
	_, _ = parseType1Outlines(csBomb, len(csBomb), 0)
}

// ---------------------------------------------------------------------------
// [72] CFF2 ItemVariationStore offset aliasing & per-blend scalar caching
// ---------------------------------------------------------------------------

func TestAudit72_CFF2VarStoreAndBlendDoS(t *testing.T) {
	// 1. vsLen == 0 must return nil cleanly.
	if vs := parseCFF2VarStore([]byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 0}, 0); vs != nil {
		t.Errorf("parseCFF2VarStore(vsLen=0) = %+v, want nil", vs)
	}

	// 2. Aliased data offsets: 200 entries pointing to the same ItemVariationData.
	const nData = 200
	var store bytes.Buffer
	putBE16(&store, 1) // format
	regListOff := uint32(8 + nData*4)
	putBE32(&store, regListOff)
	putBE16(&store, nData)
	dataOff := regListOff + 10
	for i := 0; i < nData; i++ {
		putBE32(&store, dataOff)
	}
	// RegionList (10 bytes): axisCount=1, regionCount=1, [0, 1.0, 1.0]
	putBE16(&store, 1)
	putBE16(&store, 1)
	putBE16(&store, 0)
	putBE16(&store, 16384)
	putBE16(&store, 16384)
	// Single ItemVariationData: itemCount=1, shortCount=1, regIdxCount=1, regIdx=[0]
	putBE16(&store, 1)
	putBE16(&store, 1)
	putBE16(&store, 1)
	putBE16(&store, 0)

	var wrapped bytes.Buffer
	putBE16(&wrapped, uint16(store.Len()))
	wrapped.Write(store.Bytes())

	vs := parseCFF2VarStore(wrapped.Bytes(), 0)
	if vs == nil || len(vs.dataRegs) != nData {
		t.Fatalf("parseCFF2VarStore aliased failed: %+v", vs)
	}
	// All aliased entries share the same deduplicated region index slice.
	if &vs.dataRegs[0][0] != &vs.dataRegs[nData-1][0] {
		t.Errorf("parseCFF2VarStore did not deduplicate aliased dOff slices")
	}

	// 3. Repeated blend operations with varCoords == nil and non-nil varCoords.
	// Stack per blend (n=1, k=1): base(10), delta(20), k(1), op(16=blend) -> pushes 10 + 20*scalar.
	var cs bytes.Buffer
	// Push 10, then 500 blends of (delta=20, k=1) popping/using result cleanly.
	cs.Write([]byte{149, 159, 140, 16}) // 10, 20, 1, blend -> 10 + 20*s
	cs.Write([]byte{139, 21})           // 0, rmoveto -> moves to (10+20*s, 0)
	cs.Write([]byte{149, 139, 5})       // rlineto (10, 0)
	cs.Write([]byte{139, 149, 5})       // rlineto (0, 10)

	runNoVar := type2Run{font: &cffOutlines{isCFF2: true, vstore: vs}}
	runNoVar.exec(cs.Bytes(), 0)
	runNoVar.closeContour()
	if len(runNoVar.out.contours) != 1 || math.Abs(runNoVar.out.contours[0].pts[0].x-10) > 1e-6 {
		t.Errorf("CFF2 blend with nil varCoords failed: %+v", runNoVar.out.contours)
	}

	runVar := type2Run{font: &cffOutlines{isCFF2: true, vstore: vs, varCoords: []float64{0.5}}}
	runVar.exec(cs.Bytes(), 0)
	runVar.closeContour()
	if len(runVar.out.contours) != 1 || math.Abs(runVar.out.contours[0].pts[0].x-20) > 1e-6 {
		t.Errorf("CFF2 blend with varCoords=0.5 = %+v, want x0=20", runVar.out.contours)
	}
}

// ---------------------------------------------------------------------------
// [73] Aliased Private/Subrs offsets across CFF1/CFF2 FDArray dedup & budget
// ---------------------------------------------------------------------------

func TestAudit73_CFFFDArraySubrDedupAndBudget(t *testing.T) {
	// Build a CFF2 font with 100 Font DICTs in FDArray all pointing to the same local Subrs INDEX.
	buildCFF2Index := func(items [][]byte) []byte {
		var b bytes.Buffer
		putBE32(&b, uint32(len(items)))
		if len(items) == 0 {
			return b.Bytes()
		}
		b.WriteByte(4) // offSize=4
		off := uint32(1)
		putBE32(&b, off)
		for _, it := range items {
			off += uint32(len(it))
			putBE32(&b, off)
		}
		for _, it := range items {
			b.Write(it)
		}
		return b.Bytes()
	}
	encInt32 := func(v int) []byte {
		return []byte{29, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
	}

	subrItems := make([][]byte, 10)
	for i := range subrItems {
		subrItems[i] = []byte{11} // return
	}
	localSubrsIdx := buildCFF2Index(subrItems)
	// Private DICT: Subrs offset = len(privDict) (right after Private DICT)
	privDict := append(encInt32(6), 19) // 5-byte int32 + op 19 = 6 bytes

	// Layout:
	// [0..5): header
	// [5..5+topLen): topDICT (CharStrings=17, FDArray=12 36)
	// gsubrs (4 bytes empty)
	// csIdx
	// fdArrayIdx (100 Font DICTs, each pointing to privOff)
	// privDict (6 bytes)
	// localSubrsIdx
	csIdx := buildCFF2Index([][]byte{{}})
	makeFDArray := func(privOff int) []byte {
		var fd []byte
		fd = append(fd, encInt32(len(privDict))...)
		fd = append(fd, encInt32(privOff)...)
		fd = append(fd, 18) // Private
		items := make([][]byte, 100)
		for i := range items {
			items[i] = fd
		}
		return buildCFF2Index(items)
	}
	makeTop := func(csOff, fdArrOff int) []byte {
		var d []byte
		d = append(d, encInt32(csOff)...)
		d = append(d, 17)
		d = append(d, encInt32(fdArrOff)...)
		d = append(d, 12, 36)
		return d
	}
	topLen := len(makeTop(0, 0))
	csOff := 5 + topLen + 4
	fdArrOff := csOff + len(csIdx)
	fdArrLen := len(makeFDArray(0))
	privOff := fdArrOff + fdArrLen

	var cff2 bytes.Buffer
	cff2.Write([]byte{2, 0, 5, 0, byte(topLen)})
	cff2.Write(makeTop(csOff, fdArrOff))
	putBE32(&cff2, 0) // empty gsubrs
	cff2.Write(csIdx)
	cff2.Write(makeFDArray(privOff))
	cff2.Write(privDict)
	cff2.Write(localSubrsIdx)

	out, err := parseCFF2Outlines(cff2.Bytes(), nil)
	if err != nil {
		t.Fatalf("parseCFF2Outlines: %v", err)
	}
	if len(out.fdSubrs) != 100 || len(out.fdSubrs[0]) != 10 {
		t.Fatalf("unexpected fdSubrs shape: len=%d sub0=%d", len(out.fdSubrs), len(out.fdSubrs[0]))
	}
	if &out.fdSubrs[0][0] != &out.fdSubrs[99][0] {
		t.Errorf("CFF2 FDArray did not deduplicate aliased local Subrs slices!")
	}
}

// ---------------------------------------------------------------------------
// [74] FDSelect Format 3 & Format 4 monotonicity + 16-bit CFF2 FD indices
// ---------------------------------------------------------------------------

func TestAudit74_CFFFDSelectMonotonicAnd16Bit(t *testing.T) {
	// 1. Format 3 non-monotonic overlapping ranges [0..10], [5..10] -> must return nil.
	var bad3 bytes.Buffer
	bad3.WriteByte(3)
	putBE16(&bad3, 2)  // nRanges=2
	putBE16(&bad3, 0)  // first=0
	bad3.WriteByte(0)  // fd=0
	putBE16(&bad3, 10) // next/first=10? Make second start BEFORE previous end -> impossible in fmt3 unless next < first!
	bad3.WriteByte(1)
	putBE16(&bad3, 5) // sentinel=5 < first(10) -> non-monotonic!
	if got := parseFDSelect(bad3.Bytes(), 0, 20); got != nil {
		t.Errorf("parseFDSelect fmt3 accepted non-monotonic range: %v", got)
	}

	// 2. Format 4 non-monotonic range (first=10, sentinel=5) -> must return nil.
	var bad4 bytes.Buffer
	bad4.WriteByte(4)
	putBE32(&bad4, 2) // nRanges=2
	putBE32(&bad4, 0)
	putBE16(&bad4, 0)
	putBE32(&bad4, 10)
	putBE16(&bad4, 1)
	putBE32(&bad4, 5) // sentinel < 10
	if got := parseCFF2FDSelect(bad4.Bytes(), 0, 20); got != nil {
		t.Errorf("parseCFF2FDSelect fmt4 accepted non-monotonic range: %v", got)
	}

	// 3. Format 4 with nRanges > nGlyphs -> must return nil.
	var over4 bytes.Buffer
	over4.WriteByte(4)
	putBE32(&over4, 5) // nRanges=5 > nGlyphs=2
	for i := 0; i < 5; i++ {
		putBE32(&over4, uint32(i))
		putBE16(&over4, 0)
	}
	putBE32(&over4, 5)
	if got := parseCFF2FDSelect(over4.Bytes(), 0, 2); got != nil {
		t.Errorf("parseCFF2FDSelect fmt4 accepted nRanges > nGlyphs: %v", got)
	}

	// 4. Valid Format 4 with 16-bit FD index 300 (> 255) preserves fdSelect16[1] == 300!
	var good4 bytes.Buffer
	good4.WriteByte(4)
	putBE32(&good4, 2)
	putBE32(&good4, 0)
	putBE16(&good4, 0)
	putBE32(&good4, 1)
	putBE16(&good4, 300) // > 255!
	putBE32(&good4, 2)
	fd8, fd16 := parseCFF2FDSelect16(good4.Bytes(), 0, 2)
	if len(fd8) != 2 || len(fd16) != 2 || fd16[1] != 300 {
		t.Fatalf("parseCFF2FDSelect16 failed to preserve 16-bit FD 300: fd8=%v fd16=%v", fd8, fd16)
	}
}

// ---------------------------------------------------------------------------
// [75]/[195]/[208] Font.WithPredefinedCMap sanitization, vertical mode, Poppler & gopdf rendering
// ---------------------------------------------------------------------------

func TestAudit75_PredefinedCMapSanitizeAndRender(t *testing.T) {
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}

	// 1. PDF Name injection and unknown CMap names must be rejected (returns baseFont unchanged).
	injected := baseFont.WithPredefinedCMap("UniJIS-UTF16-H /Evil 1")
	if injected != baseFont {
		t.Errorf("WithPredefinedCMap accepted injected PDF name")
	}
	unknown := baseFont.WithPredefinedCMap("NotARealCMap-H")
	if unknown != baseFont {
		t.Errorf("WithPredefinedCMap accepted unknown CMap name")
	}

	// 2. Vertical predefined CMap preserves vertical writing mode (/Identity-V + /DW2).
	vFont := baseFont.WithPredefinedCMap("UniJIS-UTF16-V")
	if !vFont.vertical {
		t.Errorf("WithPredefinedCMap(UniJIS-UTF16-V) did not set vertical=true")
	}
	vDoc := New()
	vp := vDoc.AddPage()
	vp.SetFont(vFont, 14)
	vp.Text(72, 700, "Vert")
	vBytes := docBytes(t, vDoc)
	if !bytes.Contains(vBytes, []byte("/Encoding /Identity-V")) || !bytes.Contains(vBytes, []byte("/DW2 [880 -1000]")) {
		t.Errorf("vertical predefined CMap missing /Identity-V or /DW2")
	}
	checkWithQPDF(t, vBytes, "")

	// 3. Baseline Identity-H vs Predefined CMaps ("UniJIS-UTF16-H", "UniGB-UTF16-H", "90ms-RKSJ-H").
	const sample = "Hello Predef"
	renderDoc := func(f *Font) ([]byte, image.Image, RenderReport, string) {
		doc := New()
		p := doc.AddPage()
		p.SetFont(f, 18)
		p.Text(72, 700, sample)
		pdf := docBytes(t, doc)
		checkWithQPDF(t, pdf, "")
		r := NewReaderOrFail(t, pdf)
		txt, err := r.PageText(0)
		if err != nil {
			t.Fatalf("PageText: %v", err)
		}
		img, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 96, IncludeText: true})
		if err != nil {
			t.Fatalf("RenderPageDetail: %v", err)
		}
		return pdf, img, rep, txt
	}

	_, baseImg, baseRep, _ := renderDoc(baseFont)
	baseInk := countNonWhiteInk(baseImg)
	if baseInk == 0 {
		t.Fatal("baseline Identity-H produced 0 ink pixels")
	}

	for _, name := range []string{"UniJIS-UTF16-H", "UniGB-UTF16-H", "90ms-RKSJ-H", "Identity-H"} {
		pf := baseFont.WithPredefinedCMap(name)
		pdf, img, rep, txt := renderDoc(pf)
		if !strings.Contains(txt, sample) {
			t.Errorf("%s: PageText = %q, want %q", name, txt, sample)
		}
		if rep.Glyphs != baseRep.Glyphs {
			t.Errorf("%s: gopdf rendered %d glyphs, want %d", name, rep.Glyphs, baseRep.Glyphs)
		}
		if ink := countNonWhiteInk(img); ink != baseInk {
			t.Errorf("%s: gopdf inkPx = %d, want baseline %d", name, ink, baseInk)
		}

		// Cross-check with Poppler (pdftotext + pdftoppm) if installed.
		if pdftotext, err := exec.LookPath("pdftotext"); err == nil {
			tmpDir := t.TempDir()
			pdfPath := filepath.Join(tmpDir, "in.pdf")
			if err := os.WriteFile(pdfPath, pdf, 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(pdftotext, pdfPath, "-").CombinedOutput()
			if err != nil {
				t.Fatalf("%s: pdftotext failed: %v (%s)", name, err, out)
			}
			if !strings.Contains(string(out), sample) {
				t.Errorf("%s: pdftotext = %q, want %q", name, string(out), sample)
			}
			if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
				prefix := filepath.Join(tmpDir, "page")
				if out, err := exec.Command(pdftoppm, "-png", "-r", "96", pdfPath, prefix).CombinedOutput(); err != nil {
					t.Fatalf("%s: pdftoppm failed: %v (%s)", name, err, out)
				}
				pngPath := prefix + "-1.png"
				rawPNG, err := os.ReadFile(pngPath)
				if err != nil {
					t.Fatalf("%s: read pdftoppm output: %v", name, err)
				}
				img, err := png.Decode(bytes.NewReader(rawPNG))
				if err != nil {
					t.Fatalf("%s: decode pdftoppm png: %v", name, err)
				}
				if popInk := countNonWhiteInk(img); popInk < 100 {
					t.Errorf("%s: Poppler rendered only %d ink pixels (blank/garbled?)", name, popInk)
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// [76] uint32 wraparound in parseEncodingCMapStream begincidrange at 0xFFFFFFFF
// ---------------------------------------------------------------------------

func TestAudit76_CMapBeginCIDRangeMaxUint32(t *testing.T) {
	src := `
/CIDInit /ProcSet findresource begin
1 begincodespacerange
<0000> <FFFF>
endcodespacerange
1 begincidrange
<FFFFFFFF> <FFFFFFFF> 10
endcidrange
1 begincidchar
<0041> 5
endcidchar
end`
	spec := &cmapSpec{}
	parseEncodingCMapStream([]byte(src), spec)
	if spec.cidMap[0xFFFFFFFF] != 10 {
		t.Errorf("cidMap[0xFFFFFFFF] = %d, want 10", spec.cidMap[0xFFFFFFFF])
	}
	if spec.cidMap[0x0041] != 5 {
		t.Errorf("cidMap[0x0041] = %d, want 5 (subsequent section dropped?)", spec.cidMap[0x0041])
	}
	if len(spec.cidMap) != 2 {
		t.Errorf("cidMap polluted by uint32 wraparound: len=%d, want 2", len(spec.cidMap))
	}
}

// ---------------------------------------------------------------------------
// [77] Font.WithCustomCMap sanitized-empty name, non-BMP runes, duplicate-GID runes
// ---------------------------------------------------------------------------

func TestAudit77_CustomCMapNameNonBMPAndDupGID(t *testing.T) {
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	gidA := baseFont.ttf.cmap['A']
	gidB := baseFont.ttf.cmap['B']
	if gidA == 0 || gidB == 0 {
		t.Skip("system font missing A or B")
	}

	// 1. Sanitized-empty name must fall back to GOPDF-UTF16-H / GOPDF-UTF16-V instead of disabling custom CMap.
	fEmptyH := baseFont.WithCustomCMap("   ///", false)
	if fEmptyH.customCMap != "GOPDF-UTF16-H" {
		t.Errorf("WithCustomCMap(empty, false).customCMap = %q, want GOPDF-UTF16-H", fEmptyH.customCMap)
	}
	fEmptyV := baseFont.WithCustomCMap("()<>", true)
	if fEmptyV.customCMap != "GOPDF-UTF16-V" {
		t.Errorf("WithCustomCMap(empty, true).customCMap = %q, want GOPDF-UTF16-V", fEmptyV.customCMap)
	}

	// 2. Clone font adding a non-BMP rune (U+1F600 -> gidA) and duplicate-GID rune (U+212B -> gidA).
	ttfCopy := *baseFont.ttf
	ttfCopy.cmap = make(map[rune]uint16, len(baseFont.ttf.cmap)+2)
	for k, v := range baseFont.ttf.cmap {
		ttfCopy.cmap[k] = v
	}
	ttfCopy.cmap[0x1F600] = gidA // 😀 (non-BMP -> 4-byte UTF-16BE surrogate pair)
	ttfCopy.cmap[0x212B] = gidA  // Å (Angstrom sign sharing gidA with 'A')
	f := *baseFont
	f.ttf = &ttfCopy
	cf := f.WithCustomCMap("NonBMP-Test", false)

	doc := New()
	p := doc.AddPage()
	p.SetFont(cf, 14)
	want := "A😀\u212BB"
	p.Text(72, 700, want)

	pdfBytes := docBytes(t, doc)
	checkWithQPDF(t, pdfBytes, "")

	r := NewReaderOrFail(t, pdfBytes)
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	if !strings.Contains(txt, want) {
		t.Errorf("CustomCMap non-BMP + dup-GID round-trip failed: got %q (%x), want %q (%x)", txt, []rune(txt), want, []rune(want))
	}
	_, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 96, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPageDetail: %v", err)
	}
	if rep.Glyphs != 4 {
		t.Errorf("CustomCMap RenderPageDetail drew %d glyphs, want 4", rep.Glyphs)
	}
}

// ---------------------------------------------------------------------------
// [78] Custom CMap per-byte codespace matching & unmapped CID -> .notdef (0)
// ---------------------------------------------------------------------------

func TestAudit78_CustomCMapPerByteCodespaceAndUnmappedCID(t *testing.T) {
	src := `
/CIDInit /ProcSet findresource begin
2 begincodespacerange
<8140> <9FFC>
<810000> <9F3FFF>
endcodespacerange
1 begincidchar
<0041> 10
endcidchar
end`
	spec := &cmapSpec{}
	parseEncodingCMapStream([]byte(src), spec)
	// Byte sequence 0x82 0x20 0x01: byte 1 (0x20) is OUTSIDE [0x40..0xFC], so it must NOT
	// match the 2-byte range <8140> <9FFC>; it must match the 3-byte range <810000> <9F3FFF>!
	code, width := spec.nextCode([]byte{0x82, 0x20, 0x01}, 0)
	if width != 3 || code != 0x822001 {
		t.Errorf("per-byte codespace match failed: got (code=0x%X, width=%d), want (0x822001, 3)", code, width)
	}

	// Unmapped code must map to CID 0 (.notdef), NOT return raw code 0x0042.
	if cid := spec.mapCID(0x0041); cid != 10 {
		t.Errorf("mapCID(0x0041) = %d, want 10", cid)
	}
	if cid := spec.mapCID(0x0042); cid != 0 {
		t.Errorf("mapCID(unmapped 0x0042) = %d, want 0 (.notdef)", cid)
	}
}

// ---------------------------------------------------------------------------
// [79] decodePredefinedUTF16 unpaired surrogates & redaction codeSlice spans
// ---------------------------------------------------------------------------

func TestAudit79_DecodePredefinedUTF16SurrogatesAndSpans(t *testing.T) {
	// 1. Unpaired high surrogate followed by 'A' must emit U+FFFD + 'A' (not swallow 'A').
	s1, spans1 := decodePredefinedUTF16([]byte{0xD8, 0x00, 0x00, 0x41})
	if s1 != "\uFFFDA" {
		t.Errorf("unpaired high surrogate + 'A' = %q (%x), want \"\\uFFFDA\"", s1, []rune(s1))
	}
	if len(spans1) != 2 {
		t.Errorf("spans1 len = %d, want 2", len(spans1))
	}

	// 2. Unpaired low surrogate followed by 'B' must emit U+FFFD + 'B'.
	s2, _ := decodePredefinedUTF16([]byte{0xDC, 0x00, 0x00, 0x42})
	if s2 != "\uFFFDB" {
		t.Errorf("unpaired low surrogate + 'B' = %q (%x), want \"\\uFFFDB\"", s2, []rune(s2))
	}

	// 3. Valid surrogate pair "A😀B": spans must align with 2-byte code units AND keep
	// both surrogate halves together under TextRun.codeSlice without leaking half-surrogates!
	raw := []byte{0x00, 0x41, 0xD8, 0x3D, 0xDE, 0x00, 0x00, 0x42}
	s3, spans3 := decodePredefinedUTF16(raw)
	if s3 != "A😀B" {
		t.Fatalf("decodePredefinedUTF16(A😀B) = %q, want %q", s3, "A😀B")
	}
	if len(spans3)*2 != len(raw) {
		t.Fatalf("len(spans3)*2 = %d != len(raw) = %d (spans=%v)", len(spans3)*2, len(raw), spans3)
	}
	run := TextRun{
		Text:     s3,
		codes:    raw,
		codeText: spans3,
		codeStep: 2,
	}
	// Byte offsets in UTF-8 "A😀B": 'A'=[0,1), '😀'=[1,5), 'B'=[5,6).
	if got := run.codeSlice(0, 1); !bytes.Equal(got, []byte{0x00, 0x41}) {
		t.Errorf("codeSlice('A') = %X, want 0041", got)
	}
	if got := run.codeSlice(1, 5); !bytes.Equal(got, []byte{0xD8, 0x3D, 0xDE, 0x00}) {
		t.Errorf("codeSlice('😀') = %X, want D83DDE00", got)
	}
	if got := run.codeSlice(5, 6); !bytes.Equal(got, []byte{0x00, 0x42}) {
		t.Errorf("codeSlice('B') = %X, want 0042 (leaked low surrogate?)", got)
	}
}

// ---------------------------------------------------------------------------
// [80] CFF predefined Encoding 1 (Adobe ExpertEncoding)
// ---------------------------------------------------------------------------

func TestAudit80_CFFExpertEncoding(t *testing.T) {
	checks := map[byte]string{
		0x20: "space",
		0x41: "asuperior",
		0x44: "dsuperior",
		0xA1: "exclamdownsmall",
		0xE1: "Aacutesmall",
		0xF7: "OEsmall",
	}
	for code, want := range checks {
		if got := cffExpertEncodingNames[code]; got != want {
			t.Errorf("cffExpertEncodingNames[0x%02X] = %q, want %q", code, got, want)
		}
	}

	// Build a minimal CFF1 with Encoding = 1 (ExpertEncoding) and charset including asuperior (SID 253).
	header := []byte{1, 0, 4, 4}
	nameIdx := buildCFFIndex([][]byte{[]byte("ExpFont")})
	strIdx := buildCFFIndex(nil)
	gsubrIdx := buildCFFIndex(nil)
	csIdx := buildCFFIndex([][]byte{{14}, {14}})
	charset := []byte{0, 0x00, 253} // gid 1 -> SID 253 ("asuperior")
	encInt32 := func(v int) []byte {
		return []byte{29, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
	}
	buildTop := func(chOff, csOff int) []byte {
		var d []byte
		d = append(d, encInt32(chOff)...)
		d = append(d, 15)      // charset
		d = append(d, 140, 16) // Encoding = 1 (ExpertEncoding)
		d = append(d, encInt32(csOff)...)
		d = append(d, 17) // CharStrings
		return buildCFFIndex([][]byte{d})
	}
	topIdx := buildTop(0, 0)
	base := len(header) + len(nameIdx) + len(topIdx) + len(strIdx) + len(gsubrIdx)
	topIdx = buildTop(base, base+len(charset))
	var cff []byte
	cff = append(cff, header...)
	cff = append(cff, nameIdx...)
	cff = append(cff, topIdx...)
	cff = append(cff, strIdx...)
	cff = append(cff, gsubrIdx...)
	cff = append(cff, charset...)
	cff = append(cff, csIdx...)

	out, err := parseCFFOutlines(cff)
	if err != nil {
		t.Fatalf("parseCFFOutlines(ExpertEncoding): %v", err)
	}
	if out.encoding[0x41] != 1 {
		t.Errorf("CFF ExpertEncoding: code 0x41 ('asuperior') mapped to GID %d, want 1", out.encoding[0x41])
	}
}

// ---------------------------------------------------------------------------
// [81] Type 1 Flex records points in OtherSubr 2 (not moveTo)
// ---------------------------------------------------------------------------

func TestAudit81_Type1FlexOtherSubr2(t *testing.T) {
	// Type 1 charstring helper: encode small int (-107..107 -> v+139).
	num := func(v int) byte { return byte(v + 139) }
	// Standard Flex pattern with split hmoveto + vmoveto before OtherSubr 2,
	// plus a zero-delta OtherSubr 2 without any preceding move:
	//   hsbw(0, 500) -> 0 500 hsbw(13) -> use 2-byte num for 500
	//   rmoveto (0, 0)
	//   callothersubr(0, 1) -> start flex
	//   hmoveto(10) vmoveto(0) callothersubr(0, 2) -> ref point (10, 0)
	//   rmoveto(10, 5) callothersubr(0, 2) -> p1 (20, 5)
	//   callothersubr(0, 2)                -> p2 (20, 5) (zero-delta, no move!)
	//   rmoveto(10, 0) callothersubr(0, 2) -> p3 (30, 5)
	//   rmoveto(10, 0) callothersubr(0, 2) -> p4 (40, 5)
	//   rmoveto(10, -5) callothersubr(0, 2) -> p5 (50, 0)
	//   rmoveto(10, 0) callothersubr(0, 2) -> p6 (60, 0)
	//   50 60 0 callothersubr(3, 0) -> end flex (2 cubics!)
	//   endchar (14)
	var cs []byte
	// rmoveto(0, 0)
	cs = append(cs, num(0), num(0), 21)
	// callothersubr(n=0, othersubr=1)
	cs = append(cs, num(0), num(1), 12, 16)
	// ref: split hmoveto(10) + vmoveto(0) + othersubr 2
	cs = append(cs, num(10), 22, num(0), 4, num(0), num(2), 12, 16)
	// p1: rmoveto(10, 5) + othersubr 2
	cs = append(cs, num(10), num(5), 21, num(0), num(2), 12, 16)
	// p2: zero-delta othersubr 2 with NO move
	cs = append(cs, num(0), num(2), 12, 16)
	// p3..p6
	cs = append(cs, num(10), num(0), 21, num(0), num(2), 12, 16)
	cs = append(cs, num(10), num(0), 21, num(0), num(2), 12, 16)
	cs = append(cs, num(10), num(-5), 21, num(0), num(2), 12, 16)
	cs = append(cs, num(10), num(0), 21, num(0), num(2), 12, 16)
	// end flex: depth=50, finalX=60, finalY=0, n=3, othersubr=0
	cs = append(cs, num(50), num(60), num(0), num(3), num(0), 12, 16)
	// closepath + endchar
	cs = append(cs, 9, 14)

	run := &type1Run{font: &type1Outlines{}}
	run.exec(cs, 0)
	if len(run.out.contours) != 1 {
		t.Fatalf("Type 1 Flex produced %d contours, want 1", len(run.out.contours))
	}
	pts := run.out.contours[0].pts
	// Start point (0,0) + 2 flattened cubic curves (8 segments each) = 17 points:
	// start=(0,0), mid=(30,5), end=(60,0).
	if len(pts) != 17 {
		t.Fatalf("Type 1 Flex produced %d points, want 17 (start + 2 cubics): %+v", len(pts), pts)
	}
	mid := pts[8]
	if math.Abs(mid.x-30) > 1e-6 || math.Abs(mid.y-5) > 1e-6 {
		t.Errorf("Type 1 Flex mid point = (%v,%v), want (30,5)", mid.x, mid.y)
	}
	last := pts[len(pts)-1]
	if math.Abs(last.x-60) > 1e-6 || math.Abs(last.y-0) > 1e-6 {
		t.Errorf("Type 1 Flex end point = (%v,%v), want (60,0)", last.x, last.y)
	}
}

// ---------------------------------------------------------------------------
// [82] buildStaticCFF1FromOutlines preserves non-default FontMatrix
// ---------------------------------------------------------------------------

func TestAudit82_BuildStaticCFF1FontMatrix(t *testing.T) {
	fm := matrix{1.0 / 2048.0, 0, 0, 1.0 / 2048.0, 0, 0}
	src := &cffOutlines{
		fontMatrix:  fm,
		charstrings: [][]byte{{14}, {139, 139, 21, 14}},
	}
	baked := buildStaticCFF1FromOutlines(src, map[uint16]bool{0: true, 1: true}, 2, "TestFM")
	parsed, err := parseCFFOutlines(baked)
	if err != nil {
		t.Fatalf("parseCFFOutlines(baked): %v", err)
	}
	if math.Abs(parsed.fontMatrix[0]-fm[0]) > 1e-9 || math.Abs(parsed.fontMatrix[3]-fm[3]) > 1e-9 {
		t.Errorf("baked FontMatrix = %v, want %v", parsed.fontMatrix, fm)
	}
}

// ---------------------------------------------------------------------------
// [95] Embedded custom CMap stream encrypts /Registry and /Ordering in encrypted PDFs
// ---------------------------------------------------------------------------

func TestAudit95_EncryptedCustomCMapStream(t *testing.T) {
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	cf := baseFont.WithCustomCMap("EncCMap", false)

	methods := []struct {
		name   string
		method EncryptionMethod
	}{
		{"AES128", AES128},
		{"AES256", AES256},
		{"AES256GCM", AES256GCM},
	}

	for _, tc := range methods {
		for _, compObj := range []bool{false, true} {
			doc := New()
			doc.CompressObjects = compObj
			doc.Encrypt("userpass", "ownerpass", AllowAll, tc.method)
			p := doc.AddPage()
			p.SetFont(cf, 16)
			p.Text(72, 700, "Encrypted Custom CMap")

			pdfBytes := docBytes(t, doc)
			// Raw encrypted PDF must NOT contain unencrypted literal /Registry (Adobe) or /Ordering (Identity)!
			if bytes.Contains(pdfBytes, []byte("/Registry (Adobe)")) {
				t.Errorf("%s (compObj=%v): raw encrypted PDF contains unencrypted /Registry (Adobe)", tc.name, compObj)
			}
			if bytes.Contains(pdfBytes, []byte("/Ordering (Identity)")) {
				t.Errorf("%s (compObj=%v): raw encrypted PDF contains unencrypted /Ordering (Identity)", tc.name, compObj)
			}

			r, err := NewReaderPassword(pdfBytes, "userpass")
			if err != nil {
				t.Fatalf("%s (compObj=%v): NewReaderPassword: %v", tc.name, compObj, err)
			}
			txt, err := r.PageText(0)
			if err != nil {
				t.Fatalf("%s (compObj=%v): PageText: %v", tc.name, compObj, err)
			}
			if !strings.Contains(txt, "Encrypted Custom CMap") {
				t.Errorf("%s (compObj=%v): PageText = %q, want %q", tc.name, compObj, txt, "Encrypted Custom CMap")
			}
			img, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 96, IncludeText: true})
			if err != nil {
				t.Fatalf("%s (compObj=%v): RenderPageDetail: %v", tc.name, compObj, err)
			}
			if rep.Glyphs == 0 || countNonWhiteInk(img) == 0 {
				t.Errorf("%s (compObj=%v): RenderPageDetail drew 0 glyphs/ink (GCM/CMap decrypt failed?)", tc.name, compObj)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// [192] subsetCFF rejects negative / truncated Private DICT Subrs offsets
// ---------------------------------------------------------------------------

func TestAudit192_SubsetCFFInvalidLocalSubrsOffset(t *testing.T) {
	buildBadSubrsCFF := func(subrsRel int) []byte {
		header := []byte{1, 0, 4, 4}
		nameIdx := buildCFFIndex([][]byte{[]byte("BadSubr")})
		strIdx := buildCFFIndex(nil)
		gsubrIdx := buildCFFIndex(nil)
		csIdx := buildCFFIndex([][]byte{{14}, {14}})
		charset := []byte{0, 0, 34} // gid 1 -> 'A'
		// Place a valid 1-item INDEX right before Private DICT so negative offset lands on it!
		decoyIdx := buildCFFIndex([][]byte{{11}}) // 6 bytes
		encInt32 := func(v int) []byte {
			return []byte{29, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
		}
		privDict := append(encInt32(subrsRel), 19) // 6 bytes: Subrs = subrsRel
		buildTop := func(chOff, csOff, prOff int) []byte {
			var d []byte
			d = append(d, encInt32(chOff)...)
			d = append(d, 15)
			d = append(d, encInt32(csOff)...)
			d = append(d, 17)
			d = append(d, encInt32(len(privDict))...)
			d = append(d, encInt32(prOff)...)
			d = append(d, 18)
			return buildCFFIndex([][]byte{d})
		}
		topIdx := buildTop(0, 0, 0)
		base := len(header) + len(nameIdx) + len(topIdx) + len(strIdx) + len(gsubrIdx)
		chOff := base
		csOff := chOff + len(charset)
		decoyOff := csOff + len(csIdx)
		prOff := decoyOff + len(decoyIdx)
		topIdx = buildTop(chOff, csOff, prOff)
		var out []byte
		out = append(out, header...)
		out = append(out, nameIdx...)
		out = append(out, topIdx...)
		out = append(out, strIdx...)
		out = append(out, gsubrIdx...)
		out = append(out, charset...)
		out = append(out, csIdx...)
		out = append(out, decoyIdx...)
		out = append(out, privDict...)
		return out
	}

	for _, rel := range []int{-6, 1} {
		badCFF := buildBadSubrsCFF(rel)
		if _, err := subsetCFF(badCFF, map[uint16]bool{0: true, 1: true}, 2); err == nil {
			t.Errorf("subsetCFF(localSubrsRel=%d) unexpectedly succeeded, want error", rel)
		}

		// Also verify end-to-end ParseFont -> Document.WriteTo never panics!
		head := make([]byte, 54)
		binary.BigEndian.PutUint32(head[0:], 0x00010000)
		binary.BigEndian.PutUint16(head[18:], 1000)
		maxp := make([]byte, 6)
		binary.BigEndian.PutUint32(maxp[0:], 0x00005000)
		binary.BigEndian.PutUint16(maxp[4:], 2)
		hhea := make([]byte, 36)
		binary.BigEndian.PutUint32(hhea[0:], 0x00010000)
		binary.BigEndian.PutUint16(hhea[4:], 800)
		binary.BigEndian.PutUint16(hhea[6:], u16s(-200))
		binary.BigEndian.PutUint16(hhea[34:], 2)
		hmtx := make([]byte, 8)
		binary.BigEndian.PutUint16(hmtx[0:], 500)
		binary.BigEndian.PutUint16(hmtx[4:], 500)
		var cmap bytes.Buffer
		putBE16(&cmap, 0)
		putBE16(&cmap, 1)
		putBE16(&cmap, 3)
		putBE16(&cmap, 1)
		putBE32(&cmap, 12)
		putBE16(&cmap, 6)
		putBE16(&cmap, 12)
		putBE16(&cmap, 0)
		putBE16(&cmap, 'A')
		putBE16(&cmap, 1)
		putBE16(&cmap, 1)

		otf := buildMinimalSFNT(0x4F54544F, map[string][]byte{
			"CFF ": badCFF,
			"head": head,
			"maxp": maxp,
			"hhea": hhea,
			"hmtx": hmtx,
			"cmap": cmap.Bytes(),
		})
		f, err := ParseFont(otf)
		if err != nil {
			t.Fatalf("ParseFont(rel=%d): %v", rel, err)
		}
		doc := New()
		p := doc.AddPage()
		p.SetFont(f, 12)
		p.Text(72, 700, "A")
		var out bytes.Buffer
		if _, err := doc.WriteTo(&out); err != nil {
			t.Fatalf("Document.WriteTo(rel=%d): %v", rel, err)
		}
	}
}
