package gopdf

import (
	"bytes"
	"encoding/binary"
	"math"
	"sync"
)

// Pure-Go ICC v2.1 colour profile generators for PDF/A and PDF/X OutputIntents
// (/DestOutputProfile, ISO 19005 / ISO 15930 / ICC.1:2001-04).
//
// Everything is generated locally in memory with zero external data files.

var (
	srgbProfileOnce sync.Once
	srgbProfileData []byte

	cmykProfileOnce sync.Once
	cmykProfileData []byte
)

// sRGB D50-adapted primaries (IEC 61966-2-1 / ICC v2).
var (
	srgbRedXYZ   = [3]float64{0.4360747, 0.2225045, 0.0139322}
	srgbGreenXYZ = [3]float64{0.3850649, 0.7168786, 0.0971045}
	srgbBlueXYZ  = [3]float64{0.1430804, 0.0606169, 0.7141733}
)

// BuildSRGBProfile returns a valid, compact ICC v2.1 sRGB monitor profile
// suitable for /ICCBased colour spaces and PDF/A /DestOutputProfile streams.
func BuildSRGBProfile() []byte {
	srgbProfileOnce.Do(func() {
		srgbProfileData = generateSRGBProfile()
	})
	return append([]byte(nil), srgbProfileData...)
}

// BuildCMYKProfile returns a valid, compact ICC v2.1 generic CMYK output
// profile (with all required 'prtr' tags: A2B0/1/2, B2A0/1/2, gamt, wtpt, bkpt,
// desc, cprt) suitable for /ICCBased CMYK colour spaces and PDF/X
// /DestOutputProfile streams.
func BuildCMYKProfile() []byte {
	cmykProfileOnce.Do(func() {
		cmykProfileData = generateCMYKProfile()
	})
	return append([]byte(nil), cmykProfileData...)
}

// SetOutputIntentProfile sets a custom ICC profile embedded as /DestOutputProfile
// on the OutputIntent written by SetPDFA or SetPDFX. components must match the
// ICC profile's device channel count (1 for Gray, 3 for RGB, 4 for CMYK).
func (d *Document) SetOutputIntentProfile(icc []byte, components int) {
	d.outputIntentICC = append([]byte(nil), icc...)
	d.outputIntentN = components
}

type iccTagEntry struct {
	sig  string
	data []byte
	ref  string // optional: share offset/size with another earlier tag
}

func assembleICCProfile(deviceClass, colorSpace, pcs string, tags []iccTagEntry) []byte {
	hdr := make([]byte, 128)
	// Version 2.1.0.0
	binary.BigEndian.PutUint32(hdr[8:12], 0x02100000)
	copy(hdr[12:16], deviceClass)
	copy(hdr[16:20], colorSpace)
	copy(hdr[20:24], pcs)
	// Date: 2020-01-01 00:00:00
	binary.BigEndian.PutUint16(hdr[24:26], 2020)
	binary.BigEndian.PutUint16(hdr[26:28], 1)
	binary.BigEndian.PutUint16(hdr[28:30], 1)
	copy(hdr[36:40], "acsp")
	// PCS Illuminant: D50
	writeS15Fixed16(hdr[68:72], whiteD50[0])
	writeS15Fixed16(hdr[72:76], whiteD50[1])
	writeS15Fixed16(hdr[76:80], whiteD50[2])
	copy(hdr[80:84], "gpdf")

	tableOffset := 128
	dataOffset := tableOffset + 4 + len(tags)*12

	type loc struct{ off, size uint32 }
	locs := make(map[string]loc, len(tags))
	var payload bytes.Buffer

	table := make([]byte, 4+len(tags)*12)
	binary.BigEndian.PutUint32(table[0:4], uint32(len(tags)))

	for i, t := range tags {
		var l loc
		if t.ref != "" {
			l = locs[t.ref]
		} else {
			for payload.Len()%4 != 0 {
				payload.WriteByte(0)
			}
			l = loc{
				off:  uint32(dataOffset + payload.Len()),
				size: uint32(len(t.data)),
			}
			payload.Write(t.data)
			locs[t.sig] = l
		}
		rec := 4 + i*12
		copy(table[rec:rec+4], t.sig)
		binary.BigEndian.PutUint32(table[rec+4:rec+8], l.off)
		binary.BigEndian.PutUint32(table[rec+8:rec+12], l.size)
	}
	for payload.Len()%4 != 0 {
		payload.WriteByte(0)
	}

	totalSize := len(hdr) + len(table) + payload.Len()
	binary.BigEndian.PutUint32(hdr[0:4], uint32(totalSize))

	out := make([]byte, 0, totalSize)
	out = append(out, hdr...)
	out = append(out, table...)
	out = append(out, payload.Bytes()...)
	return out
}

func writeS15Fixed16(dst []byte, v float64) {
	q := int32(math.Round(v * 65536.0))
	binary.BigEndian.PutUint32(dst, uint32(q))
}

func iccDescTag(desc string) []byte {
	ascii := append([]byte(desc), 0)
	// ICC v2 textDescriptionType: 'desc'(4) + reserved(4) + asciiLen(4) + ascii +
	// unicodeLang(4) + unicodeCount(4) + scriptCode(2) + macCount(1) + macName(67)
	out := make([]byte, 12+len(ascii)+78)
	copy(out[0:4], "desc")
	binary.BigEndian.PutUint32(out[8:12], uint32(len(ascii)))
	copy(out[12:12+len(ascii)], ascii)
	return out
}

func iccTextTag(text string) []byte {
	raw := append([]byte(text), 0)
	out := make([]byte, 8+len(raw))
	copy(out[0:4], "text")
	copy(out[8:], raw)
	return out
}

func iccXYZTag(xyz [3]float64) []byte {
	out := make([]byte, 20)
	copy(out[0:4], "XYZ ")
	writeS15Fixed16(out[8:12], xyz[0])
	writeS15Fixed16(out[12:16], xyz[1])
	writeS15Fixed16(out[16:20], xyz[2])
	return out
}

func srgbDecode(u float64) float64 {
	if u <= 0.04045 {
		return u / 12.92
	}
	return math.Pow((u+0.055)/1.055, 2.4)
}

func generateSRGBProfile() []byte {
	const n = 256
	trc := make([]byte, 12+n*2)
	copy(trc[0:4], "curv")
	binary.BigEndian.PutUint32(trc[8:12], n)
	for i := 0; i < n; i++ {
		v := srgbDecode(float64(i) / float64(n-1))
		q := uint16(math.Round(clamp01(v) * 65535.0))
		binary.BigEndian.PutUint16(trc[12+i*2:14+i*2], q)
	}
	return assembleICCProfile("mntr", "RGB ", "XYZ ", []iccTagEntry{
		{sig: "desc", data: iccDescTag("sRGB IEC61966-2.1")},
		{sig: "cprt", data: iccTextTag("Public Domain")},
		{sig: "wtpt", data: iccXYZTag(whiteD50)},
		{sig: "bkpt", data: iccXYZTag([3]float64{0, 0, 0})},
		{sig: "rXYZ", data: iccXYZTag(srgbRedXYZ)},
		{sig: "gXYZ", data: iccXYZTag(srgbGreenXYZ)},
		{sig: "bXYZ", data: iccXYZTag(srgbBlueXYZ)},
		{sig: "rTRC", data: trc},
		{sig: "gTRC", ref: "rTRC"},
		{sig: "bTRC", ref: "rTRC"},
	})
}

func srgbToXYZD50(r, g, b float64) [3]float64 {
	lr, lg, lb := srgbDecode(clamp01(r)), srgbDecode(clamp01(g)), srgbDecode(clamp01(b))
	return [3]float64{
		srgbRedXYZ[0]*lr + srgbGreenXYZ[0]*lg + srgbBlueXYZ[0]*lb,
		srgbRedXYZ[1]*lr + srgbGreenXYZ[1]*lg + srgbBlueXYZ[1]*lb,
		srgbRedXYZ[2]*lr + srgbGreenXYZ[2]*lg + srgbBlueXYZ[2]*lb,
	}
}

func generateCMYKProfile() []byte {
	const u1f15 = 65535.0 / 32768.0
	// Realistic media black point for CMYK print, exactly representable in 8-bit mft1 CLUT.
	const bpVal = (2.0 / 255.0) * u1f15
	bkpt := [3]float64{bpVal, bpVal, bpVal}
	const grid = 3

	// A2B0: mft1 4-in (CMYK) -> 3-out (PCS XYZ), grid=3.
	var a2b bytes.Buffer
	a2b.WriteString("mft1")
	a2b.Write([]byte{0, 0, 0, 0, 4, 3, grid, 0})
	// Identity 3x3 matrix.
	var mat [36]byte
	writeS15Fixed16(mat[0:4], 1)
	writeS15Fixed16(mat[16:20], 1)
	writeS15Fixed16(mat[32:36], 1)
	a2b.Write(mat[:])
	// 4 identity 256-entry input tables.
	var idTbl [256]byte
	for i := 0; i < 256; i++ {
		idTbl[i] = byte(i)
	}
	for c := 0; c < 4; c++ {
		a2b.Write(idTbl[:])
	}
	// 3^4 CLUT entries (CMYK -> linear sRGB -> D50 XYZ scaled to [bkpt, whiteD50]).
	for ci := 0; ci < grid; ci++ {
		c := float64(ci) / float64(grid-1)
		for mi := 0; mi < grid; mi++ {
			m := float64(mi) / float64(grid-1)
			for yi := 0; yi < grid; yi++ {
				y := float64(yi) / float64(grid-1)
				for ki := 0; ki < grid; ki++ {
					k := float64(ki) / float64(grid-1)
					rgb := cmykRGB(c, m, y, k)
					xyz := srgbToXYZD50(rgb[0], rgb[1], rgb[2])
					for j := 0; j < 3; j++ {
						// Map [0, whiteD50[j]] -> [bkpt[j], whiteD50[j]]
						scaled := bkpt[j] + (xyz[j]/whiteD50[j])*(whiteD50[j]-bkpt[j])
						q := math.Round(clamp01(scaled/u1f15) * 255.0)
						a2b.WriteByte(byte(q))
					}
				}
			}
		}
	}
	// 3 identity 256-entry output tables.
	for c := 0; c < 3; c++ {
		a2b.Write(idTbl[:])
	}

	// B2A0: mft1 3-in (PCS XYZ) -> 4-out (CMYK), grid=3.
	var b2a bytes.Buffer
	b2a.WriteString("mft1")
	b2a.Write([]byte{0, 0, 0, 0, 3, 4, grid, 0})
	b2a.Write(mat[:])
	for c := 0; c < 3; c++ {
		b2a.Write(idTbl[:])
	}
	for xi := 0; xi < grid; xi++ {
		x := (float64(xi) / float64(grid-1)) * u1f15
		for yi := 0; yi < grid; yi++ {
			y := (float64(yi) / float64(grid-1)) * u1f15
			for zi := 0; zi < grid; zi++ {
				z := (float64(zi) / float64(grid-1)) * u1f15
				rgb := xyzD50ToSRGB([3]float64{x, y, z})
				c0, m0, y0 := 1-rgb[0], 1-rgb[1], 1-rgb[2]
				k := math.Min(c0, math.Min(m0, y0))
				var c, m, yy float64
				if k < 1 {
					c = (c0 - k) / (1 - k)
					m = (m0 - k) / (1 - k)
					yy = (y0 - k) / (1 - k)
				}
				b2a.Write([]byte{
					byte(math.Round(clamp01(c) * 255)),
					byte(math.Round(clamp01(m) * 255)),
					byte(math.Round(clamp01(yy) * 255)),
					byte(math.Round(clamp01(k) * 255)),
				})
			}
		}
	}
	for c := 0; c < 4; c++ {
		b2a.Write(idTbl[:])
	}

	// gamt: mft1 3-in (PCS XYZ) -> 1-out (0 = in gamut, 1..255 = out of gamut), grid=3.
	var gamt bytes.Buffer
	gamt.WriteString("mft1")
	gamt.Write([]byte{0, 0, 0, 0, 3, 1, grid, 0})
	gamt.Write(mat[:])
	for c := 0; c < 3; c++ {
		gamt.Write(idTbl[:])
	}
	for xi := 0; xi < grid; xi++ {
		x := (float64(xi) / float64(grid-1)) * u1f15
		for yi := 0; yi < grid; yi++ {
			y := (float64(yi) / float64(grid-1)) * u1f15
			for zi := 0; zi < grid; zi++ {
				z := (float64(zi) / float64(grid-1)) * u1f15
				d65 := mat3MulVec(bradfordD50ToD65, [3]float64{x, y, z})
				linR := 3.2404542*d65[0] - 1.5371385*d65[1] - 0.4985314*d65[2]
				linG := -0.9692660*d65[0] + 1.8760108*d65[1] + 0.0415560*d65[2]
				linB := 0.0556434*d65[0] - 0.2040259*d65[1] + 1.0572252*d65[2]
				dist := 0.0
				for _, ch := range [3]float64{linR, linG, linB} {
					if ch < 0 {
						dist += -ch
					} else if ch > 1 {
						dist += ch - 1
					}
				}
				if dist <= 0.02 {
					gamt.WriteByte(0)
				} else {
					q := math.Round(iccClamp01(dist) * 255.0)
					if q < 1 {
						q = 1
					}
					gamt.WriteByte(byte(q))
				}
			}
		}
	}
	gamt.Write(idTbl[:])

	return assembleICCProfile("prtr", "CMYK", "XYZ ", []iccTagEntry{
		{sig: "desc", data: iccDescTag("GOPDF Generic CMYK")},
		{sig: "cprt", data: iccTextTag("Public Domain")},
		{sig: "wtpt", data: iccXYZTag(whiteD50)},
		{sig: "bkpt", data: iccXYZTag(bkpt)},
		{sig: "A2B0", data: a2b.Bytes()},
		{sig: "A2B1", ref: "A2B0"},
		{sig: "A2B2", ref: "A2B0"},
		{sig: "B2A0", data: b2a.Bytes()},
		{sig: "B2A1", ref: "B2A0"},
		{sig: "B2A2", ref: "B2A0"},
		{sig: "gamt", data: gamt.Bytes()},
	})
}

// buildDestOutputProfileStream registers an ICC profile stream in d.raw and
// returns its rawRef.
func (d *Document) buildDestOutputProfileStream(icc []byte, n int) rawRef {
	data := icc
	dict := Dict{"N": int64(n)}
	if d.Compress {
		if comp, err := flateCompress(data); err == nil {
			data = comp
			dict["Filter"] = Name("FlateDecode")
		}
	}
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, &rawStream{dict: dict, data: data})
	return ref
}
