package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
)

// Pure-Go JBIG2 bi-level image encoder for PDF /Filter /JBIG2Decode
// (ISO 32000-1 §7.4.7, ITU-T T.88).

// EncodeJBIG2 encodes a bi-level image into a PDF-embedded JBIG2 stream
// (Page Information segment + Immediate Lossless Generic Region segment using
// Template 0 MQ arithmetic coding with typical prediction).
//
// pix has length width*height where 0 is white and any non-zero byte is black.
func EncodeJBIG2(pix []byte, width, height int) ([]byte, error) {
	return encodeJBIG2Stream(pix, width, height, false)
}

// EncodeJBIG2MMR encodes a bi-level image into a PDF-embedded JBIG2 stream
// using MMR (Group 4) coding inside an Immediate Lossless Generic Region.
//
// pix has length width*height where 0 is white and any non-zero byte is black.
func EncodeJBIG2MMR(pix []byte, width, height int) ([]byte, error) {
	return encodeJBIG2Stream(pix, width, height, true)
}

func encodeJBIG2Stream(pix []byte, width, height int, useMMR bool) ([]byte, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("gopdf: JBIG2 image dimensions must be positive (%dx%d)", width, height)
	}
	if uint64(width) > math.MaxUint32 || uint64(height) > math.MaxUint32 ||
		width > math.MaxInt/height || len(pix)/width < height {
		return nil, fmt.Errorf("gopdf: JBIG2 image dimensions %dx%d exceed buffer length %d", width, height, len(pix))
	}
	bm := newBitmap(width, height)
	n := width * height
	for i := 0; i < n; i++ {
		if pix[i] != 0 {
			bm.pix[i] = 1
		}
	}

	var out bytes.Buffer
	// Segment 0: Page Information (type 48).
	var pageInfo [19]byte
	binary.BigEndian.PutUint32(pageInfo[0:4], uint32(width))
	binary.BigEndian.PutUint32(pageInfo[4:8], uint32(height))
	pageInfo[16] = 1 // lossless
	writeJBIG2Segment(&out, 0, 48, pageInfo[:])

	// Segment 1: Immediate Lossless Generic Region (type 39).
	var body bytes.Buffer
	var regHdr [17]byte
	binary.BigEndian.PutUint32(regHdr[0:4], uint32(width))
	binary.BigEndian.PutUint32(regHdr[4:8], uint32(height))
	// x=0, y=0, op=0 (OR)
	body.Write(regHdr[:])

	if useMMR {
		body.WriteByte(1) // MMR flag
		body.Write(ccitt.EncodeMMR(bm.pix, width, height, true))
	} else {
		// Template 0 (bits 1-2 = 0), TPGDON = 1 (bit 3 = 8), EXTTEMPLATE = 0.
		at := [][2]int{{3, -1}, {-3, -1}, {2, -2}, {-2, -2}}
		body.WriteByte(8)
		for _, a := range at {
			body.WriteByte(byte(int8(a[0])))
			body.WriteByte(byte(int8(a[1])))
		}
		enc := newMQEncoder()
		cx := make([]mqContext, 1<<16)
		ltp := false
		for y := 0; y < height; y++ {
			var same bool
			if y == 0 {
				same = !bytes.Contains(bm.pix[:width], []byte{1})
			} else {
				same = bytes.Equal(bm.pix[y*width:(y+1)*width], bm.pix[(y-1)*width:y*width])
			}
			bit := 0
			if same != ltp {
				bit = 1
			}
			enc.encode(&cx[tpgdonContext(0)], bit)
			ltp = same
			if ltp {
				continue
			}
			for x := 0; x < width; x++ {
				enc.encode(&cx[genericContext(bm, x, y, 0, at)], int(bm.at(x, y)))
			}
		}
		body.Write(enc.flush())
	}
	writeJBIG2Segment(&out, 1, 39, body.Bytes())
	return out.Bytes(), nil
}

func writeJBIG2Segment(dst *bytes.Buffer, num, kind int, body []byte) {
	var hdr [11]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(num))
	hdr[4] = byte(kind & 0x3F)
	hdr[5] = 0 // 0 referred-to segments
	hdr[6] = 1 // page association = 1
	binary.BigEndian.PutUint32(hdr[7:11], uint32(len(body)))
	dst.Write(hdr[:])
	dst.Write(body)
}

// AddJBIG2Image registers a bi-level image compressed with JBIG2 (ISO 32000-1
// §7.4.7, /Filter /JBIG2Decode). pix has length width*height where 0 is white
// and any non-zero byte is black.
func (d *Document) AddJBIG2Image(pix []byte, width, height int) (*Image, error) {
	encoded, err := EncodeJBIG2(pix, width, height)
	if err != nil {
		return nil, err
	}
	return d.addImageData(&imageData{
		width:      width,
		height:     height,
		colorSpace: "DeviceGray",
		jbig2:      true,
		data:       encoded,
	}), nil
}
