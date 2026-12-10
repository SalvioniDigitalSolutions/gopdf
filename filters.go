package gopdf

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/ascii85"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
)

// maxDecodedStream bounds decoded stream size so a crafted file cannot
// expand into unbounded memory (decompression bomb).
const maxDecodedStream = 64 << 20

var errStreamTooLarge = errors.New("gopdf: decoded stream exceeds size limit")

// decodeStream applies the stream's /Filter chain to its raw data.
// Image-only filters (DCTDecode, JPXDecode, CCITTFaxDecode, JBIG2Decode)
// are not decoded and return an error; callers that copy streams verbatim
// never need to decode them.
func (r *Reader) decodeStream(d Dict, raw []byte) ([]byte, error) {
	filters, parms, err := r.filterChain(d)
	if err != nil {
		return nil, err
	}
	data := raw
	for i, f := range filters {
		var parm Dict
		if i < len(parms) {
			parm, _ = r.resolve(parms[i]).(Dict)
		}
		switch f {
		case "FlateDecode", "Fl":
			data, err = flateDecode(data)
		case "LZWDecode", "LZW":
			early := 1
			if v, ok := toInt(r.resolve(parm["EarlyChange"])); ok {
				early = v
			}
			data, err = lzwDecode(data, early)
		case "ASCIIHexDecode", "AHx":
			data, err = asciiHexDecode(data)
		case "ASCII85Decode", "A85":
			data, err = ascii85Decode(data)
		case "RunLengthDecode", "RL":
			data, err = runLengthDecode(data)
		case "Crypt":
			// ISO 32000-1 §7.4.10: per-stream crypt filter. When the file is
			// encrypted, decryptObject has already applied the named crypt
			// filter (or /Identity no-op). Reject non-Identity crypt filters
			// only on unencrypted files where no security handler exists.
			cfName := Name("Identity")
			if parm != nil {
				if n, ok := r.resolve(parm["Name"]).(Name); ok && n != "" {
					cfName = n
				}
			}
			if cfName != "Identity" && (r == nil || r.crypt == nil) {
				return nil, fmt.Errorf("gopdf: crypt filter /%s requires an encrypted document", cfName)
			}
		default:
			return nil, fmt.Errorf("gopdf: unsupported stream filter /%s", f)
		}
		if err != nil {
			return nil, err
		}
		if f == "FlateDecode" || f == "Fl" || f == "LZWDecode" || f == "LZW" {
			if data, err = applyPredictor(data, parm, r); err != nil {
				return nil, err
			}
		}
	}
	return data, nil
}

// filterChain normalizes /Filter and /DecodeParms to parallel slices.
func (r *Reader) filterChain(d Dict) ([]Name, []any, error) {
	var filters []Name
	switch f := r.resolve(d["Filter"]).(type) {
	case nil:
	case Name:
		filters = []Name{f}
	case Array:
		for _, e := range f {
			n, ok := r.resolve(e).(Name)
			if !ok {
				return nil, nil, errSyntax
			}
			filters = append(filters, n)
		}
	default:
		return nil, nil, errSyntax
	}
	var parms []any
	switch pm := r.resolve(d["DecodeParms"]).(type) {
	case nil:
	case Dict:
		parms = []any{pm}
	case Array:
		parms = pm
	}
	return filters, parms, nil
}

// limitedCopy copies src into a buffer, failing if it grows past the bomb
// limit.
func limitedCopy(src io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(src, maxDecodedStream+1))
	if err != nil && n == 0 {
		return nil, err
	}
	if n > maxDecodedStream {
		return nil, errStreamTooLarge
	}
	return buf.Bytes(), nil
}

func flateDecode(data []byte) ([]byte, error) {
	if zr, err := zlib.NewReader(bytes.NewReader(data)); err == nil {
		out, err := limitedCopy(zr)
		if err == nil || len(out) > 0 {
			return out, nil
		}
	}
	// Some generators write raw deflate without the zlib wrapper.
	return limitedCopy(flate.NewReader(bytes.NewReader(data)))
}

// lzwDecode implements the PDF LZW variant: MSB-first codes with an
// optional "early change" of the code width (the default in PDF).
func lzwDecode(data []byte, early int) ([]byte, error) {
	return lzwDecodeLimit(data, early, maxDecodedStream, false)
}

// lzwDecodeLimit is lzwDecode with an explicit output limit: past limit it
// returns errStreamTooLarge, or, when truncate is set, the first limit bytes.
func lzwDecodeLimit(data []byte, early, limit int, truncate bool) ([]byte, error) {
	const (
		clearCode = 256
		eodCode   = 257
	)
	table := make([][]byte, 258, 4096)
	for i := 0; i < 256; i++ {
		table[i] = []byte{byte(i)}
	}
	reset := func() { table = table[:258] }

	var out []byte
	var prev []byte
	width := 9
	bitBuf, bitCnt := uint32(0), 0
	pos := 0
	for {
		for bitCnt < width {
			if pos >= len(data) {
				return out, nil // tolerate missing EOD
			}
			bitBuf = bitBuf<<8 | uint32(data[pos])
			pos++
			bitCnt += 8
		}
		code := int(bitBuf >> uint(bitCnt-width) & (1<<uint(width) - 1))
		bitCnt -= width

		switch {
		case code == clearCode:
			reset()
			width = 9
			prev = nil
			continue
		case code == eodCode:
			return out, nil
		}
		var entry []byte
		switch {
		case code < len(table):
			entry = table[code]
		case code == len(table) && prev != nil:
			entry = append(append([]byte{}, prev...), prev[0])
		default:
			return nil, errors.New("gopdf: corrupt LZW stream")
		}
		out = append(out, entry...)
		if len(out) > limit {
			if truncate {
				return out[:limit], nil
			}
			return nil, errStreamTooLarge
		}
		if prev != nil && len(table) < 4096 {
			table = append(table, append(append([]byte{}, prev...), entry[0]))
		}
		prev = entry
		if len(table)+early >= 1<<uint(width) && width < 12 {
			width++
		}
	}
}

func asciiHexDecode(data []byte) ([]byte, error) {
	var out []byte
	var hi byte
	half := false
	for _, c := range data {
		if c == '>' {
			break
		}
		if isWS(c) {
			continue
		}
		v, err := hexVal(c)
		if err != nil {
			return nil, err
		}
		if half {
			out = append(out, hi<<4|v)
			half = false
		} else {
			hi, half = v, true
		}
	}
	if half {
		out = append(out, hi<<4)
	}
	return out, nil
}

func ascii85Decode(data []byte) ([]byte, error) {
	if i := bytes.Index(data, []byte("~>")); i >= 0 {
		data = data[:i]
	}
	return limitedCopy(ascii85.NewDecoder(bytes.NewReader(data)))
}

func runLengthDecode(data []byte) ([]byte, error) {
	var out []byte
	for i := 0; i < len(data); {
		n := int(data[i])
		i++
		switch {
		case n == 128:
			return out, nil
		case n < 128:
			if i+n+1 > len(data) {
				return nil, errSyntax
			}
			out = append(out, data[i:i+n+1]...)
			i += n + 1
		default:
			if i >= len(data) {
				return nil, errSyntax
			}
			for k := 0; k < 257-n; k++ {
				out = append(out, data[i])
			}
			i++
		}
		if len(out) > maxDecodedStream {
			return nil, errStreamTooLarge
		}
	}
	return out, nil
}

// applyPredictor reverses the PNG or TIFF predictor described by the
// filter's decode parameters.
func applyPredictor(data []byte, parm Dict, r *Reader) ([]byte, error) {
	pred := 1
	if v, ok := toInt(r.resolve(parm["Predictor"])); ok {
		pred = v
	}
	if pred <= 1 {
		return data, nil
	}
	colors := 1
	if _, has := parm["Colors"]; has {
		v, ok := toInt(r.resolve(parm["Colors"]))
		if !ok || v < 1 || v > 64 {
			return nil, errSyntax
		}
		colors = v
	}
	bpc := 8
	if _, has := parm["BitsPerComponent"]; has {
		v, ok := toInt(r.resolve(parm["BitsPerComponent"]))
		if !ok {
			return nil, errSyntax
		}
		switch v {
		case 1, 2, 4, 8, 16:
			bpc = v
		default:
			return nil, errSyntax
		}
	}
	columns := 1
	if _, has := parm["Columns"]; has {
		v, ok := toInt(r.resolve(parm["Columns"]))
		if !ok || v < 1 {
			return nil, errSyntax
		}
		columns = v
	}
	// Colors is at most 64 and BitsPerComponent 16, so a pixel's bits fit;
	// the row is checked by division so that no product can overflow.
	const maxRowBits = int64(maxDecodedStream) * 8
	pixelBits := int64(colors) * int64(bpc)
	bpp := int((pixelBits + 7) / 8)
	if int64(columns) > maxRowBits/pixelBits {
		return nil, errSyntax
	}
	rowLen := int((pixelBits*int64(columns) + 7) / 8)
	if bpp < 1 || rowLen < bpp || rowLen > maxDecodedStream {
		return nil, errSyntax
	}

	if pred == 2 { // TIFF horizontal differencing (ISO 32000-1 §7.4.4.4, 1/2/4/8/16 bpc)
		return applyTIFFPredictor(data, colors, bpc, columns, rowLen)
	}

	// PNG predictors: each row is prefixed by a filter-type byte.
	if len(data) < rowLen+1 {
		return []byte{}, nil
	}
	nRows := len(data) / (rowLen + 1)
	out := make([]byte, 0, nRows*rowLen)
	var prior []byte
	for row := 0; row+rowLen+1 <= len(data); row += rowLen + 1 {
		ft := data[row]
		cur := append([]byte{}, data[row+1:row+1+rowLen]...)
		for i := range cur {
			var left, up, upLeft byte
			if i >= bpp {
				left = cur[i-bpp]
			}
			if prior != nil {
				up = prior[i]
				if i >= bpp {
					upLeft = prior[i-bpp]
				}
			}
			switch ft {
			case 0:
			case 1:
				cur[i] += left
			case 2:
				cur[i] += up
			case 3:
				cur[i] += byte((int(left) + int(up)) / 2)
			case 4:
				cur[i] += paeth(left, up, upLeft)
			default:
				return nil, errSyntax
			}
		}
		out = append(out, cur...)
		prior = cur
	}
	return out, nil
}

func applyTIFFPredictor(data []byte, colors, bpc, columns, rowLen int) ([]byte, error) {
	if len(data) < rowLen || columns <= 1 {
		return append([]byte(nil), data...), nil
	}
	out := append([]byte(nil), data...)
	switch bpc {
	case 8:
		for row := 0; row+rowLen <= len(out); row += rowLen {
			for i := colors; i < rowLen; i++ {
				out[row+i] += out[row+i-colors]
			}
		}
		return out, nil
	case 16:
		step := colors * 2
		for row := 0; row+rowLen <= len(out); row += rowLen {
			for i := step; i+1 < rowLen; i += 2 {
				prev := uint16(out[row+i-step])<<8 | uint16(out[row+i-step+1])
				cur := uint16(out[row+i])<<8 | uint16(out[row+i+1])
				sum := cur + prev
				out[row+i] = byte(sum >> 8)
				out[row+i+1] = byte(sum)
			}
		}
		return out, nil
	case 1, 2, 4:
		mask := uint8((1 << uint(bpc)) - 1)
		nSamples := colors * columns
		remBits := (nSamples * bpc) % 8
		for row := 0; row+rowLen <= len(out); row += rowLen {
			// Decode MSB-first samples in place using the already-decoded
			// sample colors positions earlier in the row (O(1) scratch space).
			for s := colors; s < nSamples; s++ {
				prevBit := (s - colors) * bpc
				curBit := s * bpc
				prevShift := uint(8 - bpc - (prevBit % 8))
				curShift := uint(8 - bpc - (curBit % 8))
				prevVal := (out[row+prevBit/8] >> prevShift) & mask
				curIdx := row + curBit/8
				curVal := (out[curIdx] >> curShift) & mask
				sum := (curVal + prevVal) & mask
				out[curIdx] = (out[curIdx] &^ (mask << curShift)) | (sum << curShift)
			}
			if remBits != 0 {
				out[row+rowLen-1] &^= byte(1<<uint(8-remBits)) - 1
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("gopdf: TIFF predictor with %d bpc not supported", bpc)
	}
}

func paeth(a, b, c byte) byte {
	p := int(a) + int(b) - int(c)
	pa, pb, pc := abs(p-int(a)), abs(p-int(b)), abs(p-int(c))
	if pa <= pb && pa <= pc {
		return a
	}
	if pb <= pc {
		return b
	}
	return c
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// StreamFilter names a PDF stream filter (ISO 32000-1 §7.4).
type StreamFilter Name

const (
	FilterNone      StreamFilter = ""
	FilterFlate     StreamFilter = "FlateDecode"
	FilterLZW       StreamFilter = "LZWDecode"
	FilterASCII85   StreamFilter = "ASCII85Decode"
	FilterASCIIHex  StreamFilter = "ASCIIHexDecode"
	FilterRunLength StreamFilter = "RunLengthDecode"
)

// EncodeFlate compresses data using zlib (ISO 32000-1 §7.4.4 FlateDecode).
func EncodeFlate(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EncodeASCIIHex encodes data in hexadecimal terminated by '>' (ISO 32000-1 §7.4.2).
func EncodeASCIIHex(data []byte) []byte {
	out := make([]byte, hex.EncodedLen(len(data))+1)
	hex.Encode(out, data)
	for i := 0; i < len(out)-1; i++ {
		if out[i] >= 'a' && out[i] <= 'f' {
			out[i] -= 'a' - 'A'
		}
	}
	out[len(out)-1] = '>'
	return out
}

// EncodeASCII85 encodes data in Adobe ASCII85 terminated by '~>' (ISO 32000-1 §7.4.3).
func EncodeASCII85(data []byte) []byte {
	var buf bytes.Buffer
	enc := ascii85.NewEncoder(&buf)
	_, _ = enc.Write(data)
	_ = enc.Close()
	buf.WriteString("~>")
	return buf.Bytes()
}

// EncodeRunLength encodes data with PDF PackBits run-length encoding terminated
// by byte 128 (ISO 32000-1 §7.4.5).
func EncodeRunLength(data []byte) []byte {
	var out bytes.Buffer
	i := 0
	for i < len(data) {
		// Check for a run of >= 3 identical bytes (worth encoding as repeat).
		runLen := 1
		for i+runLen < len(data) && runLen < 128 && data[i+runLen] == data[i] {
			runLen++
		}
		if runLen >= 3 {
			out.WriteByte(byte(257 - runLen))
			out.WriteByte(data[i])
			i += runLen
			continue
		}
		// Otherwise accumulate a literal run up to 128 bytes, stopping before a
		// run of 3+ identical bytes.
		litStart := i
		for i < len(data) && i-litStart < 128 {
			if i+2 < len(data) && data[i] == data[i+1] && data[i] == data[i+2] {
				break
			}
			i++
		}
		litLen := i - litStart
		out.WriteByte(byte(litLen - 1))
		out.Write(data[litStart:i])
	}
	out.WriteByte(128) // EOD marker
	return out.Bytes()
}

// EncodeLZW compresses data using PDF LZW (ISO 32000-1 §7.4.4, MSB-first codes,
// EarlyChange=1, clear code 256, EOD 257).
func EncodeLZW(data []byte) []byte {
	const (
		clearCode = 256
		eodCode   = 257
		maxCode   = 4095
	)
	var out bytes.Buffer
	var bitBuf uint32
	bitCnt := 0
	emit := func(code, width int) {
		bitBuf = bitBuf<<uint(width) | uint32(code)
		bitCnt += width
		for bitCnt >= 8 {
			bitCnt -= 8
			out.WriteByte(byte(bitBuf >> uint(bitCnt)))
			bitBuf &= (1 << uint(bitCnt)) - 1
		}
	}
	flush := func() {
		if bitCnt > 0 {
			out.WriteByte(byte(bitBuf << uint(8-bitCnt)))
			bitBuf, bitCnt = 0, 0
		}
	}

	width := 9
	emit(clearCode, width)
	if len(data) == 0 {
		emit(eodCode, width)
		flush()
		return out.Bytes()
	}

	type lzwKey struct {
		prefix uint16
		next   byte
	}
	table := make(map[lzwKey]uint16, 512)
	nextCode := 258
	prefix := int(data[0])

	for i := 1; i < len(data); i++ {
		b := data[i]
		key := lzwKey{prefix: uint16(prefix), next: b}
		if code, ok := table[key]; ok {
			prefix = int(code)
			continue
		}
		emit(prefix, width)
		table[key] = uint16(nextCode)
		nextCode++
		if nextCode >= maxCode {
			emit(clearCode, width)
			clear(table)
			nextCode = 258
			width = 9
		} else if nextCode >= 1<<uint(width) && width < 12 {
			width++
		}
		prefix = int(b)
	}
	emit(prefix, width)
	emit(eodCode, width)
	flush()
	return out.Bytes()
}

// EncodeCCITTFaxG4 encodes a bi-level bitmap (one byte per pixel: 0=white,
// non-zero=black) using CCITT Group 4 / MMR compression with an EOFB marker
// (ISO 32000-1 §7.4.6, K=-1). Returns nil if dimensions are invalid or pix is
// shorter than width*height.
func EncodeCCITTFaxG4(pix []byte, width, height int) []byte {
	if width <= 0 || height <= 0 || len(pix)/width < height {
		return nil
	}
	return ccitt.EncodeMMR(pix, width, height, true)
}

// NewFilteredStream encodes raw data through one or more PDF filters in order
// (first filter applied first; PDF /Filter array lists the last-applied filter
// first for decoding) and sets /Filter on a cloned dictionary.
func NewFilteredStream(d Dict, raw []byte, filters ...StreamFilter) (*Stream, error) {
	outDict := Dict{}
	if d != nil {
		outDict = d.Clone()
	}
	delete(outDict, "Filter")
	delete(outDict, "DecodeParms")
	data := raw
	var applied []Name
	for _, f := range filters {
		if f == FilterNone {
			continue
		}
		var err error
		switch f {
		case FilterFlate:
			data, err = EncodeFlate(data)
		case FilterLZW:
			data = EncodeLZW(data)
		case FilterASCII85:
			data = EncodeASCII85(data)
		case FilterASCIIHex:
			data = EncodeASCIIHex(data)
		case FilterRunLength:
			data = EncodeRunLength(data)
		default:
			return nil, fmt.Errorf("gopdf: unsupported write filter %q", f)
		}
		if err != nil {
			return nil, err
		}
		applied = append(applied, Name(f))
	}
	if len(applied) == 1 {
		outDict["Filter"] = applied[0]
	} else if len(applied) > 1 {
		// PDF applies decoding filters from index 0 onward, so reverse encoding order.
		arr := make(Array, len(applied))
		for i := range applied {
			arr[i] = applied[len(applied)-1-i]
		}
		outDict["Filter"] = arr
	}
	return NewStream(outDict, data), nil
}
