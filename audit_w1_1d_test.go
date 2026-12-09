package gopdf

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
)

// auditW1Put16 writes a big-endian uint16 to buf.
func auditW1Put16(buf *bytes.Buffer, v uint16) {
	buf.Write([]byte{byte(v >> 8), byte(v)})
}

// auditW1Put32 writes a big-endian uint32 to buf.
func auditW1Put32(buf *bytes.Buffer, v uint32) {
	buf.Write([]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// auditW1MinimalJ2K builds a minimal 1-tile J2K codestream with optional main
// header segments and tile packet payload.
func auditW1MinimalJ2K(w, h, nComps int, extraMain []byte, codLevels, codStyle, codXform byte, tileData []byte) []byte {
	var cs bytes.Buffer
	cs.Write([]byte{0xFF, 0x4F}) // SOC
	// SIZ
	cs.Write([]byte{0xFF, 0x51})
	auditW1Put16(&cs, uint16(38+3*nComps))
	auditW1Put16(&cs, 2) // Rsiz = Part 2
	auditW1Put32(&cs, uint32(w))
	auditW1Put32(&cs, uint32(h))
	auditW1Put32(&cs, 0)
	auditW1Put32(&cs, 0)
	auditW1Put32(&cs, uint32(w))
	auditW1Put32(&cs, uint32(h))
	auditW1Put32(&cs, 0)
	auditW1Put32(&cs, 0)
	auditW1Put16(&cs, uint16(nComps))
	for i := 0; i < nComps; i++ {
		cs.Write([]byte{7, 1, 1}) // 8-bit unsigned, 1x1
	}
	// COD
	cs.Write([]byte{0xFF, 0x52, 0x00, 0x0C, 0x00, 0x00, 0x00, 0x01, 0x00, codLevels, 0x04, 0x04, codStyle, codXform})
	// QCD (derived quant style=1 with guard=2, exp=8)
	cs.Write([]byte{0xFF, 0x5C, 0x00, 0x05, 0x41, 0x40, 0x00})
	// Extra main header segments (ATK, MCT, MCC, MCO, etc.)
	cs.Write(extraMain)
	// SOT + SOD + tileData
	psot := uint32(12 + 2 + len(tileData))
	cs.Write([]byte{0xFF, 0x90, 0x00, 0x0A, 0x00, 0x00})
	auditW1Put32(&cs, psot)
	cs.Write([]byte{0x00, 0x01, 0xFF, 0x93})
	cs.Write(tileData)
	cs.Write([]byte{0xFF, 0xD9})
	return cs.Bytes()
}

// Finding [24]: Slice out-of-bounds panic in jpxReadATK on 5-byte reversible ATK segment.
func TestAuditW1_1D_F24_JPXReadATKReversibleBounds(t *testing.T) {
	// Exact 5-byte reversible ATK segment body: FF 79 00 07 10 02 01 00 00
	atkSeg := []byte{0xFF, 0x79, 0x00, 0x07, 0x10, 0x02, 0x01, 0x00, 0x00}
	cs := auditW1MinimalJ2K(4, 4, 1, atkSeg, 0, 0, 1, []byte{0x00})
	if _, err := decodeJPX(cs); err == nil {
		t.Fatal("expected error for truncated 5-byte reversible ATK segment, got nil")
	}
	// Direct calls on malformed ATK payloads must return errors without panicking.
	for i, body := range [][]byte{
		{0x10, 0x02, 0x01, 0x00, 0x00},             // reversible step truncated before beta
		{0x10, 0x02, 0x01, 0x00},                   // 4 bytes
		{0x10, 0x02},                               // 2 bytes
		{0x02, 0x02, 0x7F, 0xC0, 0x00, 0x00, 0x00}, // NaN gain
	} {
		var p jpxParams
		if err := jpxReadATK(&p, body); err == nil {
			t.Errorf("case %d: expected error for malformed ATK body %x", i, body)
		}
	}
}

// Finding [25]: Unbounded memory allocation and CPU DoS in Part 2 jpxPart2MCTTransform.
func TestAuditW1_1D_F25_JPXPart2MCTBudgetAndLimits(t *testing.T) {
	// 1. jpxReadMCC rejects duplicate component indices and nIn > len(comps).
	p := jpxParams{cod: make([]jpxCoding, 2)}
	dupInMCC := []byte{
		0, 0, 1, 0, 0, 0, 1, // Zmcc, Imcc=1, Ymcc, Qmcc=1
		1,          // Xmcc = decorrelation
		0, 2, 0, 0, // 2 inputs: duplicate component 0
		0, 1, 0, // 1 output: 0
		0, 0, 1, // Tmcc: rev=0, off=0, decor=1
	}
	if err := jpxReadMCC(&p, dupInMCC); err == nil {
		t.Error("expected jpxReadMCC to reject duplicate input component indices")
	}
	tooManyIn := []byte{
		0, 0, 1, 0, 0, 0, 1,
		1,
		0, 3, 0, 1, 2, // 3 inputs > len(p.cod)=2
		0, 1, 0,
		0, 0, 1,
	}
	if err := jpxReadMCC(&p, tooManyIn); err == nil {
		t.Error("expected jpxReadMCC to reject nIn > len(comps)")
	}
	// Too many MCO stages rejected.
	bigMCO := make([]byte, 1+200)
	bigMCO[0] = 200
	if err := jpxReadMCO(&p, bigMCO); err == nil {
		t.Error("expected jpxReadMCO to reject 200 stages")
	}

	// 2. Silent tile with mat==nil & non-zero offset charges d.budget and d.packetSteps,
	//    and a huge silent tile (4096x4096) in a tiny codestream exhausts budget and fails.
	var extra bytes.Buffer
	// MCT offset array idx=1, kind=2, float32: [+1.0]
	extra.Write([]byte{0xFF, 0x74})
	auditW1Put16(&extra, 12)
	auditW1Put16(&extra, 0)
	auditW1Put16(&extra, 1|(2<<8)|(2<<10))
	auditW1Put16(&extra, 0)
	auditW1Put32(&extra, math.Float32bits(1.0))
	// MCC idx=1: 1 stage, Xmcc=1, in=[0], out=[0], Tmcc=[0, 1 (off), 0 (decor)]
	mcc := []byte{0, 0, 1, 0, 0, 0, 1, 1, 0, 1, 0, 0, 1, 0, 0, 1, 0}
	extra.Write([]byte{0xFF, 0x75})
	auditW1Put16(&extra, uint16(2+len(mcc)))
	extra.Write(mcc)
	// MCO: 16 repetitions of MCC 1
	extra.Write([]byte{0xFF, 0x77})
	auditW1Put16(&extra, 2+1+16)
	extra.WriteByte(16)
	for i := 0; i < 16; i++ {
		extra.WriteByte(1)
	}

	// Huge 4096x4096 silent tile from tiny stream must fail with errJPX (budget exhaustion).
	csBig := auditW1MinimalJ2K(4096, 4096, 1, extra.Bytes(), 0, 0, 1, []byte{0x00})
	if _, err := decodeJPX(csBig); err == nil {
		t.Error("expected 4096x4096 repeated Part 2 MCT silent tile to exhaust decoder budget")
	}

	// Smaller 128x128 tile with 1 stage succeeds AND visibly charges packetSteps.
	var extraSmall bytes.Buffer
	extraSmall.Write([]byte{0xFF, 0x74})
	auditW1Put16(&extraSmall, 12)
	auditW1Put16(&extraSmall, 0)
	auditW1Put16(&extraSmall, 1|(2<<8)|(2<<10))
	auditW1Put16(&extraSmall, 0)
	auditW1Put32(&extraSmall, math.Float32bits(10.0))
	extraSmall.Write([]byte{0xFF, 0x75})
	auditW1Put16(&extraSmall, uint16(2+len(mcc)))
	extraSmall.Write(mcc)
	extraSmall.Write([]byte{0xFF, 0x77, 0x00, 0x04, 0x01, 0x01})
	csSmall := auditW1MinimalJ2K(128, 128, 1, extraSmall.Bytes(), 0, 0, 1, []byte{0x00})
	d := &jpxDecoder{tiles: map[int]*jpxTile{}, budget: jpxMaxPartBytes, packetSteps: jpxWorkBudget(len(csSmall))}
	if err := d.parse(csSmall); err != nil {
		t.Fatalf("parse small Part 2 MCT: %v", err)
	}
	before := d.packetSteps + d.sampleSteps
	img, err := d.decode(&jpxImage{alpha: -1})
	if err != nil {
		t.Fatalf("decode small Part 2 MCT: %v", err)
	}
	if before-(d.packetSteps+d.sampleSteps) < 4000 {
		t.Errorf("Part 2 MCT did not meter sample work: steps delta = %d", before-(d.packetSteps+d.sampleSteps))
	}
	// Part 2 MCT active -> Part 1 DC shift skipped -> sample should be 10, not 138!
	if img.planes[0][0] != 10 {
		t.Errorf("Part 2 MCT silent offset sample = %d, want 10", img.planes[0][0])
	}

	// Silent tile with zero offset and matrix skips transform with zero work.
	tZero := &jpxTile{
		params: jpxParams{
			mco: []int{1},
			mctArrays: map[int]*jpxMCTArray{
				(1 << 8) | 1: {index: 1, kind: 1, vals: []float64{2}},
				(2 << 8) | 1: {index: 1, kind: 2, vals: []float64{0}},
			},
			mcc: map[int]*jpxMCC{
				1: {index: 1, stages: []jpxMCCStage{{kind: 1, inputs: []int{0}, outputs: []int{0}, decorIdx: 1, offsetIdx: 1}}},
			},
		},
		comps: []*jpxTileComp{{x0: 0, y0: 0, x1: 1024, y1: 1024}},
	}
	dZero := &jpxDecoder{budget: 1024, packetSteps: 10}
	tr, err := jpxPart2MCTTransform(dZero, tZero, [][]int32{nil}, [][]float32{nil})
	if err != nil || dZero.budget != 1024 || dZero.packetSteps != 10 || !tr[0] {
		t.Errorf("silent zero-offset tile should skip work: err=%v budget=%d steps=%d tr=%v", err, dZero.budget, dZero.packetSteps, tr)
	}
}

// Finding [26]: Unmetered 255-step ATK synthesis and zero-length Tier-1 code-block passes.
func TestAuditW1_1D_F26_JPXUnmeteredATKAndZeroLengthT1(t *testing.T) {
	// 1. 255-step irreversible ATK marker must be rejected in jpxReadATK.
	var atk255 bytes.Buffer
	auditW1Put16(&atk255, 2|(0<<8)) // idx=2, coeffType=0 (int8), wt=0 (irreversible)
	atk255.WriteByte(1)             // gain=1
	atk255.WriteByte(255)           // 255 lifting steps
	for i := 0; i < 255; i++ {
		atk255.Write([]byte{1, 1}) // lc=1, coeff=1
	}
	var atkSeg bytes.Buffer
	atkSeg.Write([]byte{0xFF, 0x79})
	auditW1Put16(&atkSeg, uint16(2+atk255.Len()))
	atkSeg.Write(atk255.Bytes())
	cs255 := auditW1MinimalJ2K(64, 64, 1, atkSeg.Bytes(), 1, 0, 2, []byte{0x00})
	if _, err := decodeJPX(cs255); err == nil {
		t.Error("expected 255-step ATK codestream to be rejected")
	}

	// 2. Code-blocks with only zero-byte segments do NOT count as having data.
	tc := &jpxTileComp{
		res: []*jpxRes{{
			precincts: []*jpxPrecinct{{
				bands: []jpxPrecinctBand{{
					blocks: []jpxBlock{{
						x0: 0, y0: 0, x1: 64, y1: 64,
						included: true, numbps: 30,
						segs: []jpxSeg{{data: nil, passes: 88, max: 100}},
					}},
				}},
			}},
		}},
	}
	if tc.hasData() {
		t.Error("hasData() returned true for component with only zero-byte segments")
	}

	// 3. Tier-1 decodeBlockInto meters w*h*passes and fails when budget is exhausted.
	dTight := &jpxDecoder{packetSteps: 1000}
	band := &jpxBand{orient: 0, x0: 0, y0: 0, x1: 64, y1: 64, ints: make([]int32, 64*64)}
	blk := &jpxBlock{
		x0: 0, y0: 0, x1: 64, y1: 64,
		included: true, numbps: 30,
		segs: []jpxSeg{{data: []byte{0x00}, passes: 88, max: 100}},
	}
	var t1 jpxT1
	if err := dTight.decodeBlockInto(&t1, band, blk, 0x01, 0); err == nil || !dTight.workOut {
		t.Errorf("expected Tier-1 work budget exhaustion, got err=%v workOut=%v", err, dTight.workOut)
	}

	// 4. Multi-step ATK synthesis (16 steps on 1024x1024) meters against d.packetSteps.
	dATK := &jpxDecoder{packetSteps: jpxWorkBudget(600)}
	atk16 := &jpxATK{index: 2, gain: 1, steps: make([]jpxATKStep, 16)}
	tcBig := &jpxTileComp{
		x0: 0, y0: 0, x1: 1024, y1: 1024,
		res: []*jpxRes{
			{x0: 0, y0: 0, x1: 512, y1: 512, bands: []*jpxBand{{x0: 0, y0: 0, x1: 512, y1: 512}}},
			{x0: 0, y0: 0, x1: 1024, y1: 1024, bands: []*jpxBand{{}, {}, {}}},
		},
	}
	if _, err := dATK.inverseATK(tcBig, atk16); err == nil || !dATK.workOut {
		t.Errorf("expected 16-step 1024x1024 ATK to exhaust tiny work budget, got err=%v workOut=%v", err, dATK.workOut)
	}
}

// Finding [27]: Part 2 MCC Tmcc byte order, Xmcc flags, and skipping Part 1 DC shift.
func TestAuditW1_1D_F27_JPXPart2MCCTmccXmccAndDCShift(t *testing.T) {
	var p jpxParams
	// MCT decorrelation matrix idx=1 (kind=1, float32): [[2, 0], [0, 3]]
	var mctMat bytes.Buffer
	auditW1Put16(&mctMat, 0)
	auditW1Put16(&mctMat, 1|(1<<8)|(2<<10))
	auditW1Put16(&mctMat, 0)
	for _, f := range []float32{2, 0, 0, 3} {
		auditW1Put32(&mctMat, math.Float32bits(f))
	}
	jpxReadMCT(&p, mctMat.Bytes())
	// MCT offset array idx=2 (kind=2, float32): [+5, -5]
	var mctOff bytes.Buffer
	auditW1Put16(&mctOff, 0)
	auditW1Put16(&mctOff, 2|(2<<8)|(2<<10))
	auditW1Put16(&mctOff, 0)
	for _, f := range []float32{5, -5} {
		auditW1Put32(&mctOff, math.Float32bits(f))
	}
	jpxReadMCT(&p, mctOff.Bytes())

	// ISO/IEC 15444-2 Table A.25 & A.26:
	// Xmcc = 1 (decorrelation), Tmcc = [rev=1 (bit16), offsetIdx=2 (bits 8..15), decorIdx=1 (bits 0..7)].
	mccISO := []byte{
		0, 0, 1, 0, 0, 0, 1, // Zmcc, Imcc=1, Ymcc, Qmcc=1
		1,          // Xmcc = 01 (decorrelation)
		0, 2, 0, 1, // 2 inputs: 0, 1
		0, 2, 0, 1, // 2 outputs: 0, 1
		1, 2, 1, // Tmcc: rev=true, offsetIdx=2, decorIdx=1
	}
	if err := jpxReadMCC(&p, mccISO); err != nil {
		t.Fatalf("jpxReadMCC valid ISO body: %v", err)
	}
	st := p.mcc[1].stages[0]
	if !st.reversible || st.offsetIdx != 2 || st.decorIdx != 1 || st.kind != 1 {
		t.Fatalf("parsed MCC stage = %+v, want rev=true offsetIdx=2 decorIdx=1 kind=1", st)
	}
	if err := jpxReadMCO(&p, []byte{1, 1}); err != nil {
		t.Fatalf("jpxReadMCO: %v", err)
	}

	tile := &jpxTile{
		params: p,
		comps: []*jpxTileComp{
			{x0: 0, y0: 0, x1: 2, y1: 1},
			{x0: 0, y0: 0, x1: 2, y1: 1},
		},
	}
	floats := [][]float32{{10, 20}, {4, 6}}
	ints := [][]int32{nil, nil}
	jpxColourTransform(tile, ints, floats)
	if floats[0][0] != 25 || floats[0][1] != 45 || floats[1][0] != 7 || floats[1][1] != 13 {
		t.Errorf("ISO Part 2 MCT output = %v, want [[25 45] [7 13]]", floats)
	}

	// Wavelet-based Xmcc == 2 must be rejected cleanly.
	mccWavelet := append([]byte(nil), mccISO...)
	mccWavelet[7] = 2
	if err := jpxReadMCC(&p, mccWavelet); err == nil {
		t.Error("expected error for unsupported wavelet-based MCC (Xmcc=2)")
	}
	// Reserved Xmcc == 3 must be rejected cleanly.
	mccReserved := append([]byte(nil), mccISO...)
	mccReserved[7] = 3
	if err := jpxReadMCC(&p, mccReserved); err == nil {
		t.Error("expected error for reserved MCC (Xmcc=3)")
	}

	// End-to-end decode: comp 0 transformed by Part 2 MCT (offset +100) skips
	// Part 1 +128 DC shift (-> 100), while untransformed comp 1 keeps Part 1
	// +128 DC shift (-> 128).
	var extra bytes.Buffer
	extra.Write([]byte{0xFF, 0x74})
	auditW1Put16(&extra, 12)
	auditW1Put16(&extra, 0)
	auditW1Put16(&extra, 1|(2<<8)|(2<<10))
	auditW1Put16(&extra, 0)
	auditW1Put32(&extra, math.Float32bits(100.0))
	mccComp0 := []byte{0, 0, 1, 0, 0, 0, 1, 1, 0, 1, 0, 0, 1, 0, 0, 1, 0}
	extra.Write([]byte{0xFF, 0x75})
	auditW1Put16(&extra, uint16(2+len(mccComp0)))
	extra.Write(mccComp0)
	extra.Write([]byte{0xFF, 0x77, 0x00, 0x04, 0x01, 0x01})
	csDC := auditW1MinimalJ2K(2, 2, 2, extra.Bytes(), 0, 0, 1, []byte{0x00, 0x00})
	imgDC, err := decodeJPX(csDC)
	if err != nil {
		t.Fatalf("decodeJPX Part 2 DC shift test: %v", err)
	}
	if imgDC.planes[0][0] != 100 {
		t.Errorf("Part 2 transformed comp 0 = %d, want 100 (no spurious +128 Part 1 shift)", imgDC.planes[0][0])
	}
	if imgDC.planes[1][0] != 128 {
		t.Errorf("untransformed comp 1 = %d, want 128 (Part 1 DC shift preserved)", imgDC.planes[1][0])
	}
}

// Finding [28]: ROI combined with selective bypass (style & 0x01).
func TestAuditW1_1D_F28_JPXROISelectiveBypass(t *testing.T) {
	// OpenJPEG-encoded 16x16 8-bit lossless greyscale with -n 2 -b 16,16 -M 1 -ROI c=0,U=6.
	const hexVec = "ff4fff510029000000000010000000100000000000000000000000100000001000000000000000000001070101ff52000c00000001000102020101ff5c00074040484850ff5e0005000006ff640025000143726561746564206279204f70656e4a5045472076657273696f6e20322e352e34ff90000a00000000014a0001ff93df824952a14a12057e6da2d16c0a595320d519d146e0f7d2c8409a414b2c371455d75e7feb6060151f0f569d6c090b58cd458aff7f84794351b44849f7aaff7f269b64d6f40a4a81ff7f8d2ed12d0f4cb34e2aff7fcfc0dda950a54fc0eda952a143ed470a54a036462bef1d94f271514c9e01af4c6475bcb5485b3ce26474387df7b96575ce5dd544894aff1dff7ff7860a549c0c2870f5ff7f3a3c8a58ede1e5e0ff7f9e5f9e3ff4737477aaff7f2408292bf6a673936227234648ee343b7056f3fd13670428f6defd907f57d3473bea0510e9da522aff7fff32881c7200801111ff7fc7ae6180a75557522aff7f5bbeebb05bbffbb1ff7f2298be8696801d63eae57882ce03c0fbde08999c69e73ebed0edd96ab3e3846486595f041030a77999951fff7f5f4e6bff19ebefafaaff7fff7fff7c3bbbbbb815ff7fffd9"
	raw, err := hex.DecodeString(hexVec)
	if err != nil {
		t.Fatal(err)
	}
	img, err := decodeJPX(raw)
	if err != nil {
		t.Fatalf("decodeJPX ROI+bypass: %v", err)
	}
	if img.width != 16 || img.height != 16 || len(img.planes) != 1 {
		t.Fatalf("unexpected dims %dx%d comps=%d", img.width, img.height, len(img.planes))
	}
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			want := int32((x*13 + y*17 + ((x^y)&7)*11) & 255)
			if got := img.planes[0][y*16+x]; got != want {
				t.Fatalf("ROI+bypass mismatch at (%d,%d): got %d, want %d", x, y, got, want)
			}
		}
	}
}

// Finding [29]: Multi-tile-part POC segments must not overwrite earlier tile-parts' progression.
func TestAuditW1_1D_F29_JPXMultiTilePartPOC(t *testing.T) {
	// Case A: 16x16 RGB lossless with 2 tile-parts:
	//   TP0 carries POC1 = CPRL (R=0..2, C=0..3, L=1)
	//   TP1 carries POC2 = LRCP (R=2..3, C=0..3, L=1)
	const hexTwoPOC = "ff4fff51002f000000000010000000100000000000000000000000100000001000000000000000000003070101070101070101ff52000c00000001010204040001ff5c000a4040484850484850ff640025000143726561746564206279204f70656e4a5045472076657273696f6e20322e352e34ff90000a0000000000e70002ff5f000900000001020304ff93cfb44811e5dd56a26d4d49f43bd5388348d6a115afc3ea0d9f806c1f505819f750ec3a680f6ee2ac63f7041fc33e3126019f0111b21aee6f1f9d55ba8c6ad72926037fdf80981d0060581e51efeb4c16e89c82e9c3cc3d0d83cfc046fcc421f6870019f753435e22fb42f954891e932463e9bf1f090506262ca61f598891303983ff7f1e3b568a9efe190f444e9374fc57df8090246d51922761b4f959523766be59ba0106e5c3ea09bf30b8fc02c01fc28fe6e0721296771f0905ace84dac85832d7f24d6c648c2b6c2fe0454dbff90000a0000000001010102ff5f000902000001030300ff93c3ea258fb46a3f011027141eba9063e6edff4aef0b9881201fbfebc8b7a500bfa1be017ca2c1deba57cfe3908f154d8b9c048cc208e00c8f560c180ce95b4c26d56ecb51ae2c3a7f5dc7a6fbcd6b4c031c2de5235830cfff7fcfc06a7e0353f31027141ed5476f089b57128f6c750209e377b741635a375200807f4d41290915050821e776fda39d014716ea2ea8f0da0f620d1ca85e71b472ea73e5be89136300ecb0ff7fcfc05a7e02d3f30f624a733d2d73544f329ee5359cace08fbb30e334e7074d40d63c9da355b9681077f4a2d8eb8b1446477aca7f5e5448b3de26bd68c5f94e777fff7fffd9"
	// Case B: TP0 has NO POC (uses COD=LRCP for R=0..2), TP1 introduces POC = CPRL (R=2..3).
	const hexTP0CODTP1POC = "ff4fff51002f000000000010000000100000000000000000000000100000001000000000000000000003070101070101070101ff52000c00000001010204040001ff5c000a4040484850484850ff640025000143726561746564206279204f70656e4a5045472076657273696f6e20322e352e34ff90000a0000000000dc0002ff93cfb44811e5dd56a26d4d49f43bd5388348d6a115afdf80981d0060581e51efeb4c16e89c82e9c3cc3d0d83df8090246d51922761b4f959523766be59ba0106e5c3ea0d9f806c1f505819f750ec3a680f6ee2ac63f7041fc33e3126019f0111b21aee6f1f9d55ba8c6ad72926037fcfc046fcc421f6870019f753435e22fb42f954891e932463e9bf1f090506262ca61f598891303983ff7f1e3b568a9efe190f444e9374fc57c3ea09bf30b8fc02c01fc28fe6e0721296771f0905ace84dac85832d7f24d6c648c2b6c2fe0454dbff90000a0000000001010102ff5f000902000001030304ff93c3ea258fb46a3f011027141eba9063e6edff4aef0b9881201fbfebc8b7a500bfa1be017ca2c1deba57cfe3908f154d8b9c048cc208e00c8f560c180ce95b4c26d56ecb51ae2c3a7f5dc7a6fbcd6b4c031c2de5235830cfff7fcfc06a7e0353f31027141ed5476f089b57128f6c750209e377b741635a375200807f4d41290915050821e776fda39d014716ea2ea8f0da0f620d1ca85e71b472ea73e5be89136300ecb0ff7fcfc05a7e02d3f30f624a733d2d73544f329ee5359cace08fbb30e334e7074d40d63c9da355b9681077f4a2d8eb8b1446477aca7f5e5448b3de26bd68c5f94e777fff7fffd9"

	for _, tc := range []struct {
		name, vec string
	}{
		{"TP0_POC_TP1_POC", hexTwoPOC},
		{"TP0_COD_TP1_POC", hexTP0CODTP1POC},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := hex.DecodeString(tc.vec)
			if err != nil {
				t.Fatal(err)
			}
			img, err := decodeJPX(raw)
			if err != nil {
				t.Fatalf("decodeJPX: %v", err)
			}
			for y := 0; y < 16; y++ {
				for x := 0; x < 16; x++ {
					want := [3]int32{
						int32((x*11 + y*7) & 255),
						int32((x*5 + y*13 + 40) & 255),
						int32((x*17 + y*3 + 90) & 255),
					}
					for c := 0; c < 3; c++ {
						if got := img.planes[c][y*16+x]; got != want[c] {
							t.Fatalf("mismatch at (%d,%d) comp %d: got %d, want %d", x, y, c, got, want[c])
						}
					}
				}
			}
		})
	}
}

// Finding [30]: jpxParams.clone() must not share Part 2 maps across main and tiles.
func TestAuditW1_1D_F30_JPXParamsClonePart2Maps(t *testing.T) {
	main := jpxParams{
		dfs:       map[int][]byte{1: {1, 2}},
		atk:       map[int]*jpxATK{2: {index: 2, gain: 1.5}},
		mctArrays: map[int]*jpxMCTArray{(2 << 8) | 1: {index: 1, kind: 2, vals: []float64{10}}},
		mcc:       map[int]*jpxMCC{1: {index: 1, stages: []jpxMCCStage{{offsetIdx: 1}}}},
	}
	t0 := main.clone()
	t1 := main.clone()
	// Mutate t1's Part 2 maps as if tile 1 overrode them in its tile-part header.
	t1.dfs[1] = []byte{3, 3}
	t1.atk[2] = &jpxATK{index: 2, gain: 9.0}
	t1.mctArrays[(2<<8)|1] = &jpxMCTArray{index: 1, kind: 2, vals: []float64{99}}
	t1.mcc[1] = &jpxMCC{index: 1, stages: []jpxMCCStage{{offsetIdx: 9}}}

	if main.dfs[1][0] != 1 || t0.dfs[1][0] != 1 {
		t.Errorf("dfs map shared across clone: main=%v t0=%v", main.dfs[1], t0.dfs[1])
	}
	if main.atk[2].gain != 1.5 || t0.atk[2].gain != 1.5 {
		t.Errorf("atk map shared across clone: main=%v t0=%v", main.atk[2].gain, t0.atk[2].gain)
	}
	if main.mctArrays[(2<<8)|1].vals[0] != 10 || t0.mctArrays[(2<<8)|1].vals[0] != 10 {
		t.Errorf("mctArrays map shared across clone")
	}
	if main.mcc[1].stages[0].offsetIdx != 1 || t0.mcc[1].stages[0].offsetIdx != 1 {
		t.Errorf("mcc map shared across clone")
	}
}

// Finding [31]: Code-blocks with blk.numbps + roi > 30 must decode accurately (or error if > 61).
func TestAuditW1_1D_F31_JPXHighBitPlanesROI(t *testing.T) {
	// OpenJPEG-encoded 8x8 16-bit lossless images with -n 1 -ROI c=0,U=15 (31 bit-planes)
	// and -ROI c=0,U=18 (34 bit-planes).
	vecs := []struct {
		name, hexStr string
	}{
		{"ROI_U15_31bp", "ff4fff5100290000000000080000000800000000000000000000000800000008000000000000000000010f0101ff52000c00000001000004040001ff5c00044080ff5e000500000fff640025000143726561746564206279204f70656e4a5045472076657273696f6e20322e352e34ff90000a0000000000890001ff93cffc31dc111db66c49e3e4da8781f47f8138686608d72a65ea570f7f695470fa8b6fde5ec324f2237c288bfb62860fb293a75c895a65164c0e514fce0545942e8a6fc9381fd10416668b3459442571b5d95a115ae68b10bcc57cb8ba2742b0d472f8856ab6115a95644d4755d53556916956eb27a27113889c44e1ffd9"},
		{"ROI_U18_34bp", "ff4fff5100290000000000080000000800000000000000000000000800000008000000000000000000010f0101ff52000c00000001000004040001ff5c00044080ff5e0005000012ff640025000143726561746564206279204f70656e4a5045472076657273696f6e20322e352e34ff90000a0000000000890001ff93cffc31dc111db66c49e3e4da8781f47f8138686608d72a65ea570f7f695470fa8b6fde5ec324f2237c288bfb62860fb293a75c895a65164c0e514fce0545942e8a6fc9381fd10416668b3459442571b5d95a115ae68b10bcc57cb8ba2742b0d472f8856ab6115a95644d4755d53556916956eb27a27113889c44e1ffd9"},
	}
	for _, tc := range vecs {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := hex.DecodeString(tc.hexStr)
			if err != nil {
				t.Fatal(err)
			}
			img, err := decodeJPX(raw)
			if err != nil {
				t.Fatalf("decodeJPX %s: %v", tc.name, err)
			}
			for y := 0; y < 8; y++ {
				for x := 0; x < 8; x++ {
					want := int32((x*4093 + y*6131 + 1000) & 65535)
					if got := img.planes[0][y*8+x]; got != want {
						t.Fatalf("%s mismatch at (%d,%d): got %d, want %d", tc.name, x, y, got, want)
					}
				}
			}
		})
	}

	// Exceeding 61 bit-planes must return an explicit error instead of silently blanking.
	d := &jpxDecoder{packetSteps: jpxMaxPacketSteps}
	band := &jpxBand{x0: 0, y0: 0, x1: 4, y1: 4, ints: make([]int32, 16)}
	blk := &jpxBlock{x0: 0, y0: 0, x1: 4, y1: 4, included: true, numbps: 35, segs: []jpxSeg{{data: []byte{0x00}, passes: 1}}}
	var t1 jpxT1
	if err := d.decodeBlockInto(&t1, band, blk, 0, 30); err == nil {
		t.Error("expected error for blk.numbps+roi == 65 > 61")
	}
}

// Finding [32]: JP2 cdef channel association (Asoc) and non-last alpha channel.
func TestAuditW1_1D_F32_JPXCDefChannelAssociation(t *testing.T) {
	// 1. ARGB JP2: ch 0 = opacity (Asoc=0), ch 1 = R (Asoc=1), ch 2 = G (Asoc=2), ch 3 = B (Asoc=3).
	argb := &jpxImage{
		width:  1,
		height: 1,
		enumCS: 16,
		alpha:  0,
		depth:  []int{8, 8, 8, 8},
		signed: []bool{false, false, false, false},
		planes: [][]int32{{100}, {210}, {40}, {80}}, // A=100, R=210, G=40, B=80
	}
	var cdefARGB bytes.Buffer
	auditW1Put16(&cdefARGB, 4)
	auditW1Put16(&cdefARGB, 0)
	auditW1Put16(&cdefARGB, 1) // opacity
	auditW1Put16(&cdefARGB, 0)
	auditW1Put16(&cdefARGB, 1)
	auditW1Put16(&cdefARGB, 0) // colour R
	auditW1Put16(&cdefARGB, 1)
	auditW1Put16(&cdefARGB, 2)
	auditW1Put16(&cdefARGB, 0) // colour G
	auditW1Put16(&cdefARGB, 2)
	auditW1Put16(&cdefARGB, 3)
	auditW1Put16(&cdefARGB, 0) // colour B
	auditW1Put16(&cdefARGB, 3)
	jpxHeaderBox("cdef", cdefARGB.Bytes(), argb)

	// Without /ColorSpace (own + SMaskInData=1).
	imOwn := ImageRef{r: &Reader{}, stream: &rawStream{dict: Dict{"SMaskInData": int64(1)}}}
	outOwn, err := imOwn.fromJPX(argb)
	if err != nil {
		t.Fatalf("fromJPX ARGB own: %v", err)
	}
	got := outOwn.(*image.NRGBA).NRGBAAt(0, 0)
	if got != (color.NRGBA{210, 40, 80, 100}) {
		t.Errorf("ARGB own = %+v, want {210 40 80 100}", got)
	}

	// With /ColorSpace /DeviceRGB + /SMaskInData 1.
	imCS := ImageRef{r: &Reader{}, stream: &rawStream{dict: Dict{"ColorSpace": Name("DeviceRGB"), "SMaskInData": int64(1)}}}
	outCS, err := imCS.fromJPX(argb)
	if err != nil {
		t.Fatalf("fromJPX ARGB DeviceRGB: %v", err)
	}
	gotCS := outCS.(*image.NRGBA).NRGBAAt(0, 0)
	if gotCS != (color.NRGBA{210, 40, 80, 100}) {
		t.Errorf("ARGB DeviceRGB = %+v, want {210 40 80 100}", gotCS)
	}

	// 2. BGR JP2: ch 0 -> Asoc=3 (B), ch 1 -> Asoc=2 (G), ch 2 -> Asoc=1 (R).
	bgr := &jpxImage{
		width:  1,
		height: 1,
		enumCS: 16,
		alpha:  -1,
		depth:  []int{8, 8, 8},
		signed: []bool{false, false, false},
		planes: [][]int32{{20}, {120}, {240}}, // B=20, G=120, R=240
	}
	var cdefBGR bytes.Buffer
	auditW1Put16(&cdefBGR, 3)
	auditW1Put16(&cdefBGR, 0)
	auditW1Put16(&cdefBGR, 0)
	auditW1Put16(&cdefBGR, 3)
	auditW1Put16(&cdefBGR, 1)
	auditW1Put16(&cdefBGR, 0)
	auditW1Put16(&cdefBGR, 2)
	auditW1Put16(&cdefBGR, 2)
	auditW1Put16(&cdefBGR, 0)
	auditW1Put16(&cdefBGR, 1)
	jpxHeaderBox("cdef", cdefBGR.Bytes(), bgr)

	outBGR, err := (ImageRef{}).fromJPX(bgr)
	if err != nil {
		t.Fatalf("fromJPX BGR: %v", err)
	}
	gotBGR := outBGR.(*image.NRGBA).NRGBAAt(0, 0)
	if gotBGR != (color.NRGBA{240, 120, 20, 255}) {
		t.Errorf("BGR own = %+v, want {240 120 20 255}", gotBGR)
	}
}

// Finding [33]: JP2 pclr/cmap honours cmap, preserves palette-mapped alpha, sign bit, and rejects depth > 38.
func TestAuditW1_1D_F33_JPXPclrCmapPaletteAlphaAndDepth(t *testing.T) {
	// 1. 4-column RGBA palette with remapped cmap (cols [2,1,0,3]) and cdef ch 3 = opacity.
	j := &jpxImage{
		width:  2,
		height: 1,
		enumCS: 16,
		alpha:  -1,
		depth:  []int{8},
		signed: []bool{false},
		planes: [][]int32{{0, 1}},
	}
	// pclr: 2 entries, 4 cols (8-bit unsigned):
	//   entry 0: [col0=10(B), col1=50(G), col2=200(R), col3=128(A)]
	//   entry 1: [col0=30(B), col1=90(G), col2=220(R), col3=64(A)]
	pclr := []byte{
		0, 2, // 2 entries
		4,          // 4 cols
		7, 7, 7, 7, // 8-bit unsigned each
		10, 50, 200, 128,
		30, 90, 220, 64,
	}
	jpxHeaderBox("pclr", pclr, j)
	// cmap: ch0->(cmp=0,mtyp=1,pcol=2), ch1->(0,1,1), ch2->(0,1,0), ch3->(0,1,3)
	cmap := []byte{
		0, 0, 1, 2,
		0, 0, 1, 1,
		0, 0, 1, 0,
		0, 0, 1, 3,
	}
	jpxHeaderBox("cmap", cmap, j)
	var cdef bytes.Buffer
	auditW1Put16(&cdef, 4)
	auditW1Put16(&cdef, 0)
	auditW1Put16(&cdef, 0)
	auditW1Put16(&cdef, 1)
	auditW1Put16(&cdef, 1)
	auditW1Put16(&cdef, 0)
	auditW1Put16(&cdef, 2)
	auditW1Put16(&cdef, 2)
	auditW1Put16(&cdef, 0)
	auditW1Put16(&cdef, 3)
	auditW1Put16(&cdef, 3)
	auditW1Put16(&cdef, 1)
	auditW1Put16(&cdef, 0)
	jpxHeaderBox("cdef", cdef.Bytes(), j)

	im := ImageRef{r: &Reader{}, stream: &rawStream{dict: Dict{"SMaskInData": int64(1)}}}
	out, err := im.fromJPX(j)
	if err != nil {
		t.Fatalf("fromJPX RGBA palette: %v", err)
	}
	p0 := out.(*image.NRGBA).NRGBAAt(0, 0)
	p1 := out.(*image.NRGBA).NRGBAAt(1, 0)
	if p0 != (color.NRGBA{200, 50, 10, 128}) || p1 != (color.NRGBA{220, 90, 30, 64}) {
		t.Errorf("RGBA palette = (%+v, %+v), want ({200 50 10 128}, {220 90 30 64})", p0, p1)
	}

	// 2. 2-column Grey+Alpha palette with signed grey column (0x87 -> 8-bit signed).
	jg := &jpxImage{width: 2, height: 1, enumCS: 17, alpha: -1, depth: []int{8}, signed: []bool{false}, planes: [][]int32{{0, 1}}}
	pclrG := []byte{
		0, 2, 2,
		0x87, 7, // col0: 8-bit signed, col1: 8-bit unsigned
		0x80, 200, // entry 0: signed -128 -> unsigned 0, alpha 200
		0x7F, 50, // entry 1: signed +127 -> unsigned 255, alpha 50
	}
	jpxHeaderBox("pclr", pclrG, jg)
	jpxHeaderBox("cmap", []byte{0, 0, 1, 0, 0, 0, 1, 1}, jg)
	var cdefG bytes.Buffer
	auditW1Put16(&cdefG, 2)
	auditW1Put16(&cdefG, 0)
	auditW1Put16(&cdefG, 0)
	auditW1Put16(&cdefG, 1)
	auditW1Put16(&cdefG, 1)
	auditW1Put16(&cdefG, 1)
	auditW1Put16(&cdefG, 0)
	jpxHeaderBox("cdef", cdefG.Bytes(), jg)
	outG, err := im.fromJPX(jg)
	if err != nil {
		t.Fatalf("fromJPX Grey+Alpha palette: %v", err)
	}
	gp0 := outG.(*image.NRGBA).NRGBAAt(0, 0)
	gp1 := outG.(*image.NRGBA).NRGBAAt(1, 0)
	if gp0 != (color.NRGBA{0, 0, 0, 200}) || gp1 != (color.NRGBA{255, 255, 255, 50}) {
		t.Errorf("Grey+Alpha signed palette = (%+v, %+v), want ({0 0 0 200}, {255 255 255 50})", gp0, gp1)
	}

	// 3. palDepth >= 64 (or > 38) must be rejected cleanly without shift overflow.
	jBad := &jpxImage{width: 1, height: 1, alpha: -1, depth: []int{8}, signed: []bool{false}, planes: [][]int32{{0}}}
	pclr64 := make([]byte, 3+1+8)
	pclr64[1] = 1    // 1 entry
	pclr64[2] = 1    // 1 col
	pclr64[3] = 0x3F // depth = 64 (> 38)
	jpxHeaderBox("pclr", pclr64, jBad)
	if len(jBad.palette) != 0 {
		t.Errorf("expected pclr with palDepth=64 to be rejected, got %d cols", len(jBad.palette))
	}
}

// Finding [34]: ISO 15444-2 CIELab scaling/Ob offset and jplh -> cgrp -> colr recursion.
func TestAuditW1_1D_F34_JPXCIELabAndCGrpBox(t *testing.T) {
	// Build a JPX box file with jplh -> cgrp -> colr (EnumCS=14, default EP)
	// wrapping a 2x2 lossless 3-component codestream of neutral CIELab grey (128, 128, 96).
	cs := encodeJP2CodestreamLossless(2, 2, [][]int32{
		{0, 0, 0, 0},         // 128 - 128 = 0  -> L=128
		{0, 0, 0, 0},         // 128 - 128 = 0  -> a=128 (Oa=128 -> a*=0)
		{-32, -32, -32, -32}, // 96 - 128 = -32 -> b=96 (Ob=96 -> b*=0)
	}, 0)
	var cgrp, jplh, jpx bytes.Buffer
	var colr [7]byte
	colr[0] = 1
	binary.BigEndian.PutUint32(colr[3:7], 14) // EnumCS = 14 (CIELab)
	writeJP2Box(&cgrp, "colr", colr[:])
	writeJP2Box(&jplh, "cgrp", cgrp.Bytes())
	jpx.Write([]byte{0x00, 0x00, 0x00, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0A})
	writeJP2Box(&jpx, "jplh", jplh.Bytes())
	writeJP2Box(&jpx, "jp2c", cs)

	dec, err := decodeJPX(jpx.Bytes())
	if err != nil {
		t.Fatalf("decodeJPX jplh->cgrp->colr: %v", err)
	}
	if dec.enumCS != 14 {
		t.Fatalf("enumCS = %d, want 14 (missed jplh->cgrp->colr)", dec.enumCS)
	}
	img, err := (ImageRef{}).fromJPX(dec)
	if err != nil {
		t.Fatalf("fromJPX CIELab: %v", err)
	}
	px := img.(*image.NRGBA).NRGBAAt(0, 0)
	// Neutral CIELab grey (L*≈50.2, a*=0, b*=0) must convert to neutral sRGB grey (R≈G≈B≈119).
	if abs(int(px.R)-int(px.G)) > 2 || abs(int(px.G)-int(px.B)) > 2 || px.R < 100 || px.R > 140 {
		t.Errorf("CIELab neutral grey (128,128,96) -> sRGB %+v, want neutral grey ~119", px)
	}

	// Explicit EP parameters in colr (Ob=128, D65): neutral (128,128,128) -> neutral grey.
	var colrEP [35]byte
	colrEP[0] = 1
	binary.BigEndian.PutUint32(colrEP[3:7], 14)
	binary.BigEndian.PutUint32(colrEP[7:11], 100)         // RL
	binary.BigEndian.PutUint32(colrEP[11:15], 0)          // OL
	binary.BigEndian.PutUint32(colrEP[15:19], 200)        // Ra
	binary.BigEndian.PutUint32(colrEP[19:23], 128)        // Oa
	binary.BigEndian.PutUint32(colrEP[23:27], 200)        // Rb
	binary.BigEndian.PutUint32(colrEP[27:31], 128)        // Ob
	binary.BigEndian.PutUint32(colrEP[31:35], 0x00443635) // D65
	jEP := &jpxImage{
		width: 1, height: 1, alpha: -1,
		depth: []int{8, 8, 8}, signed: []bool{false, false, false},
		planes: [][]int32{{128}, {128}, {128}},
	}
	jpxHeaderBox("colr", colrEP[:], jEP)
	outEP, err := (ImageRef{}).fromJPX(jEP)
	if err != nil {
		t.Fatalf("fromJPX CIELab EP: %v", err)
	}
	pxEP := outEP.(*image.NRGBA).NRGBAAt(0, 0)
	if abs(int(pxEP.R)-int(pxEP.G)) > 2 || abs(int(pxEP.G)-int(pxEP.B)) > 2 || pxEP.R < 100 || pxEP.R > 140 {
		t.Errorf("CIELab explicit EP neutral -> sRGB %+v, want neutral grey ~119", pxEP)
	}
}

// Finding [35]: Non-8-bit /Indexed JPX images with /Decode must use JPX component depth.
func TestAuditW1_1D_F35_JPXNon8BitIndexedDecode(t *testing.T) {
	// 16-entry RGB palette where entry i has R=i*16, G=255-i*16, B=i*8.
	pal := make([]byte, 16*3)
	for i := 0; i < 16; i++ {
		pal[i*3] = byte(i * 16)
		pal[i*3+1] = byte(255 - i*16)
		pal[i*3+2] = byte(i * 8)
	}
	j4 := &jpxImage{
		width: 4, height: 1, alpha: -1,
		depth:  []int{4}, // 4-bit component (max = 15)
		signed: []bool{false},
		planes: [][]int32{{0, 5, 10, 15}},
	}
	im := ImageRef{
		r: &Reader{}, Width: 4, Height: 1, BitsPerComponent: 4,
		stream: &rawStream{dict: Dict{
			"ColorSpace": Array{Name("Indexed"), Name("DeviceRGB"), int64(15), String(pal)},
			"Decode":     Array{0.0, 15.0},
		}},
	}
	out, err := im.fromJPX(j4)
	if err != nil {
		t.Fatalf("fromJPX 4-bit Indexed /Decode [0 15]: %v", err)
	}
	for i, wantIdx := range []int{0, 5, 10, 15} {
		got := out.(*image.NRGBA).NRGBAAt(i, 0)
		want := color.NRGBA{pal[wantIdx*3], pal[wantIdx*3+1], pal[wantIdx*3+2], 255}
		if got != want {
			t.Errorf("pixel %d: got %+v, want %+v (index %d crushed?)", i, got, want, wantIdx)
		}
	}
	// Inverted /Decode [15 0] must map [0, 5, 10, 15] -> [15, 10, 5, 0].
	im.stream.dict["Decode"] = Array{15.0, 0.0}
	outInv, err := im.fromJPX(j4)
	if err != nil {
		t.Fatalf("fromJPX 4-bit Indexed /Decode [15 0]: %v", err)
	}
	for i, wantIdx := range []int{15, 10, 5, 0} {
		got := outInv.(*image.NRGBA).NRGBAAt(i, 0)
		want := color.NRGBA{pal[wantIdx*3], pal[wantIdx*3+1], pal[wantIdx*3+2], 255}
		if got != want {
			t.Errorf("inverted pixel %d: got %+v, want %+v", i, got, want)
		}
	}
}

// Finding [36]: Integer overflow panics and huge scratch allocs in applyPredictor / applyTIFFPredictor.
func TestAuditW1_1D_F36_PredictorOverflowAndAlloc(t *testing.T) {
	r := &Reader{}
	overflowParms := []Dict{
		{"Predictor": int64(2), "BitsPerComponent": int64(2), "Colors": int64((1 << 62) + 1), "Columns": int64(2)},
		{"Predictor": int64(2), "BitsPerComponent": int64(16), "Colors": int64((1 << 62) + 1), "Columns": int64(2)},
		{"Predictor": int64(12), "BitsPerComponent": int64(8), "Colors": int64((1 << 62) + 1), "Columns": int64(2)},
		{"Predictor": int64(2), "BitsPerComponent": int64(3), "Colors": int64(1), "Columns": int64(4)},
	}
	for i, parm := range overflowParms {
		if _, err := applyPredictor([]byte{0x01}, parm, r); err == nil {
			t.Errorf("case %d: expected error for crafted DecodeParms %+v", i, parm)
		}
	}

	// 1-byte stream with Predictor=2, bpc=1, Columns=536870912 must NOT allocate 512 MiB.
	parmHugeCols := Dict{"Predictor": int64(2), "BitsPerComponent": int64(1), "Colors": int64(1), "Columns": int64(536870912)}
	got, err := applyPredictor([]byte{0xAA}, parmHugeCols, r)
	if err != nil {
		t.Fatalf("unexpected error on short 1-byte stream with large Columns: %v", err)
	}
	if len(got) != 1 || got[0] != 0xAA {
		t.Errorf("got %x, want aa", got)
	}

	// Verify in-place 4-bit multi-color TIFF horizontal differencing produces exact samples.
	// 2 colors, 3 columns, 4 bpc -> rowLen = 3 bytes:
	// Original pixels: (1,2), (3,5), (6,9) -> deltas: (1,2), (2,3), (3,4) -> 0x12, 0x23, 0x34.
	out4, err := applyPredictor([]byte{0x12, 0x23, 0x34}, Dict{
		"Predictor": int64(2), "BitsPerComponent": int64(4), "Colors": int64(2), "Columns": int64(3),
	}, r)
	if err != nil {
		t.Fatalf("TIFF 4-bpc predictor: %v", err)
	}
	if !bytes.Equal(out4, []byte{0x12, 0x35, 0x69}) {
		t.Errorf("TIFF 4-bpc decoded = %x, want 123569", out4)
	}

	// Verify 1-bit TIFF predictor with trailing padding bits cleared.
	// 1 color, 5 columns, 1 bpc: deltas 1,1,0,1,1 (+ trailing 111) -> 0b11011_111 = 0xDF
	// Decoded cumulative mod 2: 1, 0, 0, 1, 0 -> 0b10010_000 = 0x90.
	out1, err := applyPredictor([]byte{0xDF}, Dict{
		"Predictor": int64(2), "BitsPerComponent": int64(1), "Colors": int64(1), "Columns": int64(5),
	}, r)
	if err != nil {
		t.Fatalf("TIFF 1-bpc predictor: %v", err)
	}
	if !bytes.Equal(out1, []byte{0x90}) {
		t.Errorf("TIFF 1-bpc decoded = %x, want 90", out1)
	}
}

// Finding [37]: EncodeCCITTFaxG4 must not hang on non-0/1 black pixels and must validate bounds.
func TestAuditW1_1D_F37_EncodeCCITTFaxG4Non01AndBounds(t *testing.T) {
	pix01 := []byte{0, 1, 1, 0, 1, 0, 1, 1}
	pixFF := []byte{0, 0xFF, 42, 0, 7, 0, 0xFE, 2}
	g4A := EncodeCCITTFaxG4(pix01, 4, 2)
	g4B := EncodeCCITTFaxG4(pixFF, 4, 2)
	if len(g4A) == 0 || !bytes.Equal(g4A, g4B) {
		t.Fatalf("EncodeCCITTFaxG4 non-0/1 mismatch: %x vs %x", g4B, g4A)
	}
	dec, _, err := ccitt.DecodeMMR(g4B, 4, 2)
	if err != nil {
		t.Fatalf("DecodeMMR: %v", err)
	}
	if !bytes.Equal(dec, pix01) {
		t.Errorf("round-trip pixels = %v, want %v", dec, pix01)
	}
	// Invalid dimensions / overflow / short slice return nil without hanging or panicking.
	if EncodeCCITTFaxG4(pixFF, 0, 2) != nil ||
		EncodeCCITTFaxG4(pixFF, 4, -1) != nil ||
		EncodeCCITTFaxG4(pixFF, 4, 3) != nil ||
		EncodeCCITTFaxG4(make([]byte, 4), 4, (1<<62)+1) != nil {
		t.Error("expected nil from EncodeCCITTFaxG4 on invalid dimensions")
	}
}

// Finding [38]: EncodeJPEG2000 / EncodeJPEG2000Lossy must support dimensions > 32768 via multiple precincts.
func TestAuditW1_1D_F38_EncodeJPEG2000WidePrecincts(t *testing.T) {
	// 32769x4 grayscale lossless (crosses 32768-pixel precinct boundary horizontally).
	const w, h = 32769, 4
	gray := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			gray.SetGray(x, y, color.Gray{Y: uint8((x*7 + y*53) & 255)})
		}
	}
	jp2, err := EncodeJPEG2000(gray)
	if err != nil {
		t.Fatalf("EncodeJPEG2000 %dx%d: %v", w, h, err)
	}
	dec, err := decodeJPX(jp2)
	if err != nil {
		t.Fatalf("decodeJPX %dx%d: %v", w, h, err)
	}
	if dec.width != w || dec.height != h {
		t.Fatalf("decoded dims = %dx%d, want %dx%d", dec.width, dec.height, w, h)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			want := int32(gray.GrayAt(x, y).Y)
			if got := dec.planes[0][y*w+x]; got != want {
				t.Fatalf("32769x4 lossless mismatch at (%d,%d): got %d, want %d", x, y, got, want)
			}
		}
	}

	// 4x32769 grayscale lossless (crosses 32768-pixel precinct boundary vertically).
	tall := image.NewGray(image.Rect(0, 0, h, w))
	for y := 0; y < w; y++ {
		for x := 0; x < h; x++ {
			tall.SetGray(x, y, color.Gray{Y: uint8((y*11 + x*37) & 255)})
		}
	}
	jp2Tall, err := EncodeJPEG2000(tall)
	if err != nil {
		t.Fatalf("EncodeJPEG2000 %dx%d: %v", h, w, err)
	}
	decTall, err := decodeJPX(jp2Tall)
	if err != nil {
		t.Fatalf("decodeJPX %dx%d: %v", h, w, err)
	}
	for y := 0; y < w; y++ {
		for x := 0; x < h; x++ {
			want := int32(tall.GrayAt(x, y).Y)
			if got := decTall.planes[0][y*h+x]; got != want {
				t.Fatalf("4x32769 lossless mismatch at (%d,%d): got %d, want %d", x, y, got, want)
			}
		}
	}

	// 32769x4 lossy (quality=95) round-trips accurately across both precincts.
	jp2Lossy, err := EncodeJPEG2000Lossy(gray, 95)
	if err != nil {
		t.Fatalf("EncodeJPEG2000Lossy %dx%d: %v", w, h, err)
	}
	decLossy, err := decodeJPX(jp2Lossy)
	if err != nil {
		t.Fatalf("decodeJPX lossy %dx%d: %v", w, h, err)
	}
	var sumErr int64
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			sumErr += int64(abs(int(decLossy.planes[0][y*w+x]) - int(gray.GrayAt(x, y).Y)))
		}
	}
	mae := float64(sumErr) / float64(w*h)
	if mae > 5.0 {
		t.Errorf("32769x4 lossy MAE = %.2f, want <= 5.0", mae)
	}
}

// Finding [39]: Signed integer overflow panic in /Indexed /Decode palette lookup.
func TestAuditW1_1D_F39_IndexedDecodeOverflow(t *testing.T) {
	pal := []byte{255, 0, 0, 0, 255, 0, 0, 0, 255}
	for i, dec := range []Array{
		{4e18, 4e18},
		{1e30, 1e30},
		{-1e30, -1e30},
		{0.0, 9e18},
	} {
		im := ImageRef{
			r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 8, ColorSpace: "Indexed",
			stream: &rawStream{
				dict: Dict{
					"Width": int64(2), "Height": int64(1), "BitsPerComponent": int64(8),
					"ColorSpace": Array{Name("Indexed"), Name("DeviceRGB"), int64(2), String(pal)},
					"Decode":     dec,
				},
				data: []byte{0, 255},
			},
		}
		out, err := im.Decode()
		if err != nil || out == nil {
			t.Errorf("case %d: unexpected Decode error=%v out=%v", i, err, out)
		}
	}
}

// Finding [40]: Unbounded image/SMask allocations and negative rowBytes panic in fromSamples / applySoftMaskWithMatte.
func TestAuditW1_1D_F40_FromSamplesAndSMaskBounds(t *testing.T) {
	// 1. Huge dimensions rejected without panic/OOM.
	for _, dims := range [][2]int{{1073741824, 1073741824}, {100000, 100000}, {65537, 1}} {
		im := ImageRef{
			r: &Reader{}, Width: dims[0], Height: dims[1], BitsPerComponent: 8, ColorSpace: "DeviceGray",
			stream: &rawStream{dict: Dict{"ColorSpace": Name("DeviceGray")}},
		}
		if _, err := im.fromSamples(nil); err == nil {
			t.Errorf("expected error for oversized dimensions %dx%d", dims[0], dims[1])
		}
	}

	// 2. Crafted BitsPerComponent overflow rejected cleanly.
	imBadBPC := ImageRef{
		r: &Reader{}, Width: 2, Height: 2, BitsPerComponent: (1 << 62) + 1, ColorSpace: "DeviceGray",
		stream: &rawStream{dict: Dict{"ColorSpace": Name("DeviceGray")}},
	}
	if _, err := imBadBPC.fromSamples([]byte{0xFF}); err == nil {
		t.Error("expected error for overflow BitsPerComponent")
	}

	// 3. bitReader negative index safety.
	br := newBitReader([]byte{0xFF}, 2, 1, 8)
	br.rowStart = -10
	if got := br.next(); got != 0 {
		t.Errorf("bitReader negative offset returned %d, want 0", got)
	}

	// 4. Orthogonal SMask amplification (10000x1 base + 1x10000 SMask) capped to base grid.
	base := image.NewNRGBA(image.Rect(0, 0, 10000, 1))
	mask := image.NewGray(image.Rect(0, 0, 1, 10000))
	mask.SetGray(0, 0, color.Gray{Y: 128})
	out := applySoftMaskWithMatte(base, mask, [3]float64{}, false)
	if out.Bounds().Dx() != 10000 || out.Bounds().Dy() != 1 {
		t.Errorf("orthogonal SMask produced %dx%d, want bounded base 10000x1", out.Bounds().Dx(), out.Bounds().Dy())
	}
}

// Finding [41]: Out-of-bounds panics on malformed /DeviceN ColorSpace arrays.
func TestAuditW1_1D_F41_DeviceNColorSpacePanics(t *testing.T) {
	cases := []Array{
		{Name("DeviceN")},
		{Name("DeviceN"), Array{}, Name("DeviceGray")},
		{Name("DeviceN"), Name("NotAnArray"), Name("DeviceGray")},
	}
	for i, cs := range cases {
		im := ImageRef{
			r: &Reader{}, Width: 2, Height: 2, BitsPerComponent: 8, ColorSpace: "DeviceN",
			stream: &rawStream{
				dict: Dict{
					"Width": int64(2), "Height": int64(2), "BitsPerComponent": int64(8),
					"ColorSpace": cs,
				},
				data: []byte{0, 0, 0, 0},
			},
		}
		if _, err := im.Decode(); err == nil {
			t.Errorf("case %d: expected error for malformed DeviceN %+v", i, cs)
		}
	}
}

// Finding [42]: Unbounded area allocation in decodeFax.
func TestAuditW1_1D_F42_DecodeFaxAreaLimit(t *testing.T) {
	imHuge := ImageRef{
		r: &Reader{}, Width: 65536, Height: 1048576, BitsPerComponent: 1, ColorSpace: "DeviceGray",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(65536), "Height": int64(1048576),
				"Filter":      Name("CCITTFaxDecode"),
				"DecodeParms": Dict{"K": int64(-1), "Columns": int64(65536)},
			},
			data: nil,
		},
	}
	if _, err := imHuge.decodeFax([]Name{"CCITTFaxDecode"}, []any{Dict{"K": int64(-1), "Columns": int64(65536)}}); err == nil {
		t.Error("expected error for 65536x1048576 CCITT image")
	}

	// Empty stream must fail before allocating 256 MiB for 16384x16384.
	imEmpty := ImageRef{
		r: &Reader{}, Width: 16384, Height: 16384, BitsPerComponent: 1, ColorSpace: "DeviceGray",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(16384), "Height": int64(16384),
				"Filter":      Name("CCITTFaxDecode"),
				"DecodeParms": Dict{"K": int64(-1), "Columns": int64(16384)},
			},
			data: nil,
		},
	}
	if _, err := imEmpty.decodeFax([]Name{"CCITTFaxDecode"}, []any{Dict{"K": int64(-1), "Columns": int64(16384)}}); err == nil {
		t.Error("expected error for empty 16384x16384 CCITT stream")
	}
}

// Finding [43]: applyDCTColorTransform strips JFIF APP0 for ColorTransform=0 and preserves existing APP14.
func TestAuditW1_1D_F43_DCTColorTransformJFIFAndAPP14(t *testing.T) {
	// Encode a solid red 8x8 JPEG, then insert a JFIF APP0 header right after SOI.
	src := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			src.SetRGBA(x, y, color.RGBA{255, 0, 0, 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, src, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	rawJpg := jpgBuf.Bytes()
	jfifAPP0 := []byte{
		0xFF, 0xE0, 0x00, 0x10,
		'J', 'F', 'I', 'F', 0x00,
		0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00,
	}
	jfifJpg := append(append([]byte(nil), rawJpg[:2]...), jfifAPP0...)
	jfifJpg = append(jfifJpg, rawJpg[2:]...)

	// 1. ColorTransform=0 on a JFIF JPEG must strip JFIF APP0 and inject APP14 transform=0,
	//    so Go's image/jpeg skips YCbCr->RGB (returning raw Y,Cb,Cr bytes as R,G,B: ~(76, 85, 255)).
	ct0 := applyDCTColorTransform(&Reader{}, jfifJpg, Dict{"ColorTransform": int64(0)})
	if bytes.Contains(ct0, []byte("JFIF\x00")) {
		t.Error("applyDCTColorTransform(0) left JFIF APP0 marker in stream")
	}
	decRaw, err := jpeg.Decode(bytes.NewReader(ct0))
	if err != nil {
		t.Fatalf("jpeg.Decode after applyDCTColorTransform(0): %v", err)
	}
	rr, gg, bb, _ := decRaw.At(4, 4).RGBA()
	// Raw YCbCr for pure red is Y≈76, Cb≈85, Cr≈255; if YCbCr->RGB ran, R would be ≈255 and B≈0.
	if rr>>8 > 140 || bb>>8 < 180 {
		t.Errorf("JFIF ColorTransform=0 still ran YCbCr->RGB: got (%d,%d,%d), want raw YCbCr ~(76,85,255)", rr>>8, gg>>8, bb>>8)
	}

	// 2. Existing Adobe APP14 marker MUST NOT be overwritten by /ColorTransform (ISO 32000-1 §7.4.8).
	ctPreserved := applyDCTColorTransform(&Reader{}, ct0, Dict{"ColorTransform": int64(1)})
	off, _, _ := jpegInspectAPP14AndComps(ctPreserved)
	if off < 0 || ctPreserved[off] != 0 {
		t.Errorf("existing Adobe APP14 transform was overwritten: off=%d val=%d, want 0", off, ctPreserved[off])
	}
}

// Finding [44]: Colour-key masking across JPXDecode, DCTDecode (RGB & CMYK), CCITT, and JBIG2.
func TestAuditW1_1D_F44_ColorKeyMaskingCodecs(t *testing.T) {
	// 1. JPXDecode with /ColorSpace + /Decode [1 0 1 0 1 0] + /Mask [255 255 0 0 0 0]:
	//    Pixel 0 is raw red (255,0,0) -> matches Mask (alpha=0), Decode turns colour to cyan.
	//    Pixel 1 is raw cyan (0,255,255) -> does NOT match Mask (alpha=255), Decode turns colour to red.
	//    Double-application bug would mistakenly mask Pixel 1 after Decode turned it red!
	srcJPX := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	srcJPX.SetNRGBA(0, 0, color.NRGBA{255, 0, 0, 255})
	srcJPX.SetNRGBA(1, 0, color.NRGBA{0, 255, 255, 255})
	jp2Bytes, err := EncodeJPEG2000(srcJPX)
	if err != nil {
		t.Fatal(err)
	}
	imJPX := ImageRef{
		r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 8, ColorSpace: "DeviceRGB", Filter: "JPXDecode",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(2), "Height": int64(1), "BitsPerComponent": int64(8),
				"ColorSpace": Name("DeviceRGB"), "Filter": Name("JPXDecode"),
				"Decode": Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
				"Mask":   Array{int64(250), int64(255), int64(0), int64(5), int64(0), int64(5)},
			},
			data: jp2Bytes,
		},
	}
	decJPX, err := imJPX.Decode()
	if err != nil {
		t.Fatalf("JPX colour-key Decode: %v", err)
	}
	_, _, _, a0 := decJPX.At(0, 0).RGBA()
	_, _, _, a1 := decJPX.At(1, 0).RGBA()
	if a0 != 0 || a1 != 0xFFFF {
		t.Errorf("JPX colour-key + Decode alpha = (%d, %d), want (0, 65535)", a0, a1)
	}

	// 2. JPXDecode WITHOUT /ColorSpace + /Mask.
	imJPXOwn := ImageRef{
		r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 8, Filter: "JPXDecode",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(2), "Height": int64(1), "Filter": Name("JPXDecode"),
				"Mask": Array{int64(250), int64(255), int64(0), int64(5), int64(0), int64(5)},
			},
			data: jp2Bytes,
		},
	}
	decJPXOwn, err := imJPXOwn.Decode()
	if err != nil {
		t.Fatalf("JPX own colour-key Decode: %v", err)
	}
	_, _, _, oa0 := decJPXOwn.At(0, 0).RGBA()
	_, _, _, oa1 := decJPXOwn.At(1, 0).RGBA()
	if oa0 != 0 || oa1 != 0xFFFF {
		t.Errorf("JPX own colour-key alpha = (%d, %d), want (0, 65535)", oa0, oa1)
	}

	// 3. DCTDecode RGB with /Decode [1 0 1 0 1 0] + /Mask matching RAW red (not post-Decode red).
	dctSrc := image.NewRGBA(image.Rect(0, 0, 16, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			dctSrc.SetRGBA(x, y, color.RGBA{255, 0, 0, 255})
		}
		for x := 8; x < 16; x++ {
			dctSrc.SetRGBA(x, y, color.RGBA{0, 255, 255, 255})
		}
	}
	var dctBuf bytes.Buffer
	if err := jpeg.Encode(&dctBuf, dctSrc, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	imDCT := ImageRef{
		r: &Reader{}, Width: 16, Height: 8, BitsPerComponent: 8, ColorSpace: "DeviceRGB", Filter: "DCTDecode",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(16), "Height": int64(8), "BitsPerComponent": int64(8),
				"ColorSpace": Name("DeviceRGB"), "Filter": Name("DCTDecode"),
				"Decode": Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
				"Mask":   Array{int64(220), int64(255), int64(0), int64(35), int64(0), int64(35)},
			},
			data: dctBuf.Bytes(),
		},
	}
	decDCT, err := imDCT.Decode()
	if err != nil {
		t.Fatalf("DCT colour-key Decode: %v", err)
	}
	_, _, _, da0 := decDCT.At(3, 4).RGBA()
	_, _, _, da1 := decDCT.At(12, 4).RGBA()
	if da0 != 0 || da1 != 0xFFFF {
		t.Errorf("DCT pre-Decode colour-key alpha = (%d, %d), want (0, 65535)", da0, da1)
	}

	// 4. DCTDecode 4-channel CMYK with 4-pair /Mask (including Adobe APP14 inversion).
	cmykImg := image.NewCMYK(image.Rect(0, 0, 2, 1))
	// With Adobe APP14, Go's CMYKAt returns 255-raw; so Go pixel (55, 255, 255, 255) = raw stored (200, 0, 0, 0).
	cmykImg.SetCMYK(0, 0, color.CMYK{C: 55, M: 255, Y: 255, K: 255})
	cmykImg.SetCMYK(1, 0, color.CMYK{C: 255, M: 255, Y: 255, K: 55}) // raw stored (0, 0, 0, 200)
	adobeHeader := []byte{0xFF, 0xD8, 0xFF, 0xEE, 0x00, 0x0E, 'A', 'd', 'o', 'b', 'e', 0, 100, 0, 0, 0, 0, 0, 0xFF, 0xDA}
	imCMYK := ImageRef{
		r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 8, ColorSpace: "DeviceCMYK",
		stream: &rawStream{dict: Dict{
			"ColorSpace": Name("DeviceCMYK"),
			"Decode":     Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
			"Mask":       Array{int64(195), int64(205), int64(0), int64(5), int64(0), int64(5), int64(0), int64(5)},
		}},
	}
	outCMYK := imCMYK.applyJPEGColorAndDecode(cmykImg, adobeHeader)
	_, _, _, ca0 := outCMYK.At(0, 0).RGBA()
	_, _, _, ca1 := outCMYK.At(1, 0).RGBA()
	if ca0 != 0 || ca1 != 0xFFFF {
		t.Errorf("CMYK DCT 4-pair colour-key alpha = (%d, %d), want (0, 65535)", ca0, ca1)
	}

	// 5. 1-bit CCITTFaxDecode and JBIG2Decode with /Mask [1 1] (masks white pixels, sample=1).
	// Pixel 0 = white (0 in EncodeCCITTFaxG4/EncodeJBIG2 -> PDF sample 1 -> Y=255),
	// Pixel 1 = black (1 in EncodeCCITTFaxG4/EncodeJBIG2 -> PDF sample 0 -> Y=0).
	biPix := []byte{0, 1}
	faxBytes := EncodeCCITTFaxG4(biPix, 2, 1)
	imFax := ImageRef{
		r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 1, ColorSpace: "DeviceGray", Filter: "CCITTFaxDecode",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(2), "Height": int64(1), "BitsPerComponent": int64(1),
				"ColorSpace":  Name("DeviceGray"),
				"Filter":      Name("CCITTFaxDecode"),
				"DecodeParms": Dict{"K": int64(-1), "Columns": int64(2), "Rows": int64(1)},
				"Mask":        Array{int64(1), int64(1)},
			},
			data: faxBytes,
		},
	}
	decFax, err := imFax.Decode()
	if err != nil {
		t.Fatalf("CCITT colour-key Decode: %v", err)
	}
	_, _, _, fa0 := decFax.At(0, 0).RGBA()
	_, _, _, fa1 := decFax.At(1, 0).RGBA()
	if fa0 != 0 || fa1 != 0xFFFF {
		t.Errorf("CCITT 1-bit /Mask [1 1] alpha = (%d, %d), want (0, 65535)", fa0, fa1)
	}

	jbigBytes, err := EncodeJBIG2(biPix, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	imJBIG := ImageRef{
		r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 1, ColorSpace: "DeviceGray", Filter: "JBIG2Decode",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(2), "Height": int64(1), "BitsPerComponent": int64(1),
				"ColorSpace": Name("DeviceGray"),
				"Filter":     Name("JBIG2Decode"),
				"Mask":       Array{int64(1), int64(1)},
			},
			data: jbigBytes,
		},
	}
	decJBIG, err := imJBIG.Decode()
	if err != nil {
		t.Fatalf("JBIG2 colour-key Decode: %v", err)
	}
	_, _, _, ja0 := decJBIG.At(0, 0).RGBA()
	_, _, _, ja1 := decJBIG.At(1, 0).RGBA()
	if ja0 != 0 || ja1 != 0xFFFF {
		t.Errorf("JBIG2 1-bit /Mask [1 1] alpha = (%d, %d), want (0, 65535)", ja0, ja1)
	}
}

// Finding [45]: applyJPEGColorAndDecode must apply ISO default /Decode range for /Lab JPEGs.
func TestAuditW1_1D_F45_LabJPEGDefaultDecode(t *testing.T) {
	// Raw 8-bit neutral Lab pixel (128, 128, 128) with Range [-100 100 -100 100] and NO /Decode:
	// Default /Decode [0 100 -100 100 -100 100] -> L*≈50.2, a*≈0.4, b*≈0.4 -> bright mid-grey (~119).
	rawImg := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			rawImg.SetRGBA(x, y, color.RGBA{128, 128, 128, 255})
		}
	}
	imLab := ImageRef{
		r: &Reader{}, Width: 2, Height: 2, BitsPerComponent: 8, ColorSpace: "Lab",
		stream: &rawStream{dict: Dict{
			"ColorSpace": Array{Name("Lab"), Dict{
				"WhitePoint": Array{0.9642, 1.0, 0.8249},
				"Range":      Array{-100.0, 100.0, -100.0, 100.0},
			}},
		}},
	}
	out := imLab.applyJPEGColorAndDecode(rawImg, nil)
	r16, g16, b16, _ := out.At(0, 0).RGBA()
	r8, g8, b8 := r16>>8, g16>>8, b16>>8
	if r8 < 100 || g8 < 100 || b8 < 100 {
		t.Errorf("Lab JPEG with omitted /Decode rendered near-black (%d,%d,%d), want mid-grey ~119", r8, g8, b8)
	}
}

// Finding [46]: EncodeJBIG2 overflow, EncodeJPEG2000WithOptions Gray+EmbedAlpha & NaN Quality, NewFilteredStream stale keys.
func TestAuditW1_1D_F46_EncoderAndFilteredStreamValidation(t *testing.T) {
	// 1. EncodeJBIG2 / EncodeJBIG2MMR int overflow check.
	if _, err := EncodeJBIG2(make([]byte, 4), 1<<32, 1<<31); err == nil {
		t.Error("expected EncodeJBIG2 overflow error for (1<<32, 1<<31)")
	}
	if _, err := EncodeJBIG2MMR(make([]byte, 4), 4, (1<<62)+1); err == nil {
		t.Error("expected EncodeJBIG2MMR overflow error for (4, (1<<62)+1)")
	}

	// 2. EncodeJPEG2000WithOptions on *image.Gray with EmbedAlpha=true emits 2 components + cdef opacity box.
	g := image.NewGray(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			g.SetGray(x, y, color.Gray{Y: uint8((x*20 + y*15) & 255)})
		}
	}
	jp2GA, err := EncodeJPEG2000WithOptions(g, JPEG2000Options{EmbedAlpha: true})
	if err != nil {
		t.Fatalf("EncodeJPEG2000WithOptions Gray+EmbedAlpha: %v", err)
	}
	decGA, err := decodeJPX(jp2GA)
	if err != nil {
		t.Fatalf("decodeJPX Gray+EmbedAlpha: %v", err)
	}
	if len(decGA.planes) != 2 || decGA.alpha != 1 {
		t.Errorf("Gray+EmbedAlpha got planes=%d alpha=%d, want planes=2 alpha=1", len(decGA.planes), decGA.alpha)
	}

	// 3. NaN / ±Inf Quality defaults cleanly in lossy EncodeJPEG2000WithOptions.
	for _, q := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		jp2Q, err := EncodeJPEG2000WithOptions(g, JPEG2000Options{Lossy: true, Quality: q})
		if err != nil {
			t.Fatalf("EncodeJPEG2000WithOptions Quality=%v: %v", q, err)
		}
		if _, err := decodeJPX(jp2Q); err != nil {
			t.Fatalf("decodeJPX Quality=%v: %v", q, err)
		}
	}

	// 4. NewFilteredStream deletes stale /Filter and /DecodeParms.
	stale := Dict{
		"Filter":      Name("ASCIIHexDecode"),
		"DecodeParms": Dict{"Predictor": int64(12)},
		"Custom":      int64(42),
	}
	sNone, err := NewFilteredStream(stale, []byte("hello"), FilterNone)
	if err != nil {
		t.Fatalf("NewFilteredStream(FilterNone): %v", err)
	}
	if _, hasF := sNone.Dict["Filter"]; hasF {
		t.Errorf("NewFilteredStream(FilterNone) left stale Filter: %v", sNone.Dict["Filter"])
	}
	if _, hasDP := sNone.Dict["DecodeParms"]; hasDP {
		t.Errorf("NewFilteredStream(FilterNone) left stale DecodeParms: %v", sNone.Dict["DecodeParms"])
	}
	if sNone.Dict["Custom"] != int64(42) {
		t.Errorf("NewFilteredStream dropped unrelated key")
	}
	sFlate, err := NewFilteredStream(stale, []byte("hello"), FilterFlate)
	if err != nil {
		t.Fatalf("NewFilteredStream(FilterFlate): %v", err)
	}
	if sFlate.Dict["Filter"] != Name("FlateDecode") {
		t.Errorf("Filter = %v, want FlateDecode", sFlate.Dict["Filter"])
	}
	if _, hasDP := sFlate.Dict["DecodeParms"]; hasDP {
		t.Errorf("NewFilteredStream(FilterFlate) left stale DecodeParms")
	}
}

// Finding [191]: AddCCITTFaxImage panics on integer overflow in width*height.
func TestAuditW1_1D_F191_AddCCITTFaxImageOverflow(t *testing.T) {
	doc := New()
	for _, tc := range []struct {
		w, h int
	}{
		{4, (1 << 62) + 1},
		{1 << 32, 1 << 31},
		{65536, 65536},
		{65537, 1},
	} {
		if _, err := doc.AddCCITTFaxImage(make([]byte, 4), tc.w, tc.h); err == nil {
			t.Errorf("expected error for AddCCITTFaxImage(%d, %d)", tc.w, tc.h)
		}
	}
}

// Finding [201]: internal/ccitt Group32D AutoDetectHeight & long T.4 EOL fill (>75 zeros).
func TestAuditW1_1D_F201_CCITTGroup32DAutoDetectAndLongFill(t *testing.T) {
	packBits := func(seq ...int) []byte {
		var out []byte
		var cur byte
		n := 0
		for _, b := range seq {
			cur = (cur << 1) | byte(b&1)
			n++
			if n == 8 {
				out = append(out, cur)
				cur, n = 0, 0
			}
		}
		if n > 0 {
			out = append(out, cur<<uint(8-n))
		}
		return out
	}
	appendCode := func(dst []int, code uint32, nbits int) []int {
		for i := nbits - 1; i >= 0; i-- {
			dst = append(dst, int((code>>uint(i))&1))
		}
		return dst
	}

	// Build a valid ITU-T T.4 Group 3 2D stream (width=8, 2 rows):
	//   Row 0: 120 leading zero fill bits + 1 (EOL with >75 zeros!), tag=1 (1D),
	//          4 white (1011) + 4 black (011) -> 0xF0.
	//   Row 1: 90 zero fill bits + 1 (EOL), tag=0 (2D), V0(1) + V0(1) -> copies row 0 -> 0xF0.
	//   RTC:   6 x (11 zeros + 1 + tag=1).
	var seq []int
	for i := 0; i < 120; i++ {
		seq = append(seq, 0)
	}
	seq = append(seq, 1, 1)          // EOL terminating 1 + tag=1 (1D)
	seq = appendCode(seq, 0b1011, 4) // 4 white
	seq = appendCode(seq, 0b011, 3)  // 4 black
	for i := 0; i < 90; i++ {
		seq = append(seq, 0)
	}
	seq = append(seq, 1, 0) // EOL terminating 1 + tag=0 (2D)
	seq = append(seq, 1, 1) // V0 + V0
	for i := 0; i < 6; i++ {
		seq = appendCode(seq, 0x001, 12) // EOL
		seq = append(seq, 1)             // tag=1 (RTC)
	}
	data := packBits(seq...)

	// 1. DecodeIntoGray with explicit height=2 and >75 zero fill bits.
	dst := image.NewGray(image.Rect(0, 0, 8, 2))
	if err := ccitt.DecodeIntoGray(dst, bytes.NewReader(data), ccitt.MSB, ccitt.Group32D, nil); err != nil {
		t.Fatalf("DecodeIntoGray Group32D >75 fill zeros: %v", err)
	}
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			if dst.GrayAt(x, y).Y != 0xFF {
				t.Fatalf("row %d col %d = %02x, want ff", y, x, dst.GrayAt(x, y).Y)
			}
		}
		for x := 4; x < 8; x++ {
			if dst.GrayAt(x, y).Y != 0x00 {
				t.Fatalf("row %d col %d = %02x, want 00", y, x, dst.GrayAt(x, y).Y)
			}
		}
	}

	// 2. NewReader with AutoDetectHeight must decode both rows (not 0 bytes!).
	gotAuto, err := io.ReadAll(ccitt.NewReader(bytes.NewReader(data), ccitt.MSB, ccitt.Group32D, 8, ccitt.AutoDetectHeight, nil))
	if err != nil {
		t.Fatalf("NewReader Group32D AutoDetectHeight: %v", err)
	}
	if !bytes.Equal(gotAuto, []byte{0xF0, 0xF0}) {
		t.Errorf("Group32D AutoDetectHeight = %x, want f0f0", gotAuto)
	}
}
