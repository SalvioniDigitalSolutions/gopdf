package gopdf

// The MQ arithmetic encoder of ITU-T T.88 Annex E, which is also the
// coder of ISO/IEC 15444-1 Annex C, and the counterpart of the decoder in
// image_jbig2.go. The JBIG2 and JPEG 2000 writers and the scan
// converter's JBIG2 masks code with it, and the JBIG2 tests build their
// streams with it.
//
// The encoder and the decoder are not mirror images: the encoder
// propagates a carry through bytes it has already emitted and stuffs a
// bit after 0xFF, the decoder reads that stuffing back and runs off the
// end of its own data on 0xFF. The round trips in image_jbig2_test.go
// exercise exactly those parts.

// mqEncoder is the arithmetic encoder. It shares mqContext and the
// probability table mqStates with the decoder.
type mqEncoder struct {
	a, c uint32
	ct   int
	bp   int
	out  []byte
}

func newMQEncoder() *mqEncoder {
	return &mqEncoder{a: 0x8000, ct: 12, bp: -1}
}

func (e *mqEncoder) byteOut() {
	// The carry test is on bit 27, and a byte that came out as 0xFF is
	// followed by a seven-bit one so that no 0xFF can be followed by a
	// byte above 0x8F — which is how the decoder knows where the coded
	// data ends.
	if e.bp >= 0 && e.out[e.bp] == 0xFF {
		e.stuff()
		return
	}
	if e.c > 0x7FFFFFF {
		if e.bp >= 0 {
			e.out[e.bp]++
			if e.out[e.bp] == 0xFF {
				e.c &= 0x7FFFFFF
				e.stuff()
				return
			}
		}
	}
	e.out = append(e.out, byte(e.c>>19))
	e.bp++
	e.c &= 0x7FFFF
	e.ct = 8
}

// stuff emits the seven-bit byte that follows an 0xFF.
func (e *mqEncoder) stuff() {
	e.out = append(e.out, byte(e.c>>20))
	e.bp++
	e.c &= 0xFFFFF
	e.ct = 7
}

func (e *mqEncoder) renorm() {
	for {
		e.a <<= 1
		e.c <<= 1
		e.ct--
		if e.ct == 0 {
			e.byteOut()
		}
		if e.a&0x8000 != 0 {
			break
		}
	}
}

// encode codes one bit in context cx.
func (e *mqEncoder) encode(cx *mqContext, bit int) {
	st := &mqStates[cx.index]
	qe := st.qe
	if bit == int(cx.mps) {
		e.a -= qe
		if e.a&0x8000 == 0 {
			if e.a < qe {
				e.a = qe
			} else {
				e.c += qe
			}
			cx.index = st.nmps
			e.renorm()
		} else {
			e.c += qe
		}
		return
	}
	e.a -= qe
	if e.a < qe {
		e.c += qe
	} else {
		e.a = qe
	}
	if st.sw == 1 {
		cx.mps = 1 - cx.mps
	}
	cx.index = st.nlps
	e.renorm()
}

// flush empties the encoder, which needs the remaining bits pushed out
// and the last byte settled, and ends the data with an 0xFF 0xAC pair,
// a marker a decoder reads as the end of the coded data (JBIG2
// termination, ITU-T T.88 Annex E.3.7).
func (e *mqEncoder) flush() []byte {
	// SETBITS.
	temp := e.c + e.a
	e.c |= 0xFFFF
	if e.c >= temp {
		e.c -= 0x8000
	}
	e.c <<= uint(e.ct)
	e.byteOut()
	e.c <<= uint(e.ct)
	e.byteOut()
	if e.bp >= 0 && e.out[e.bp] != 0xFF {
		e.out = append(e.out, 0xFF)
	}
	e.out = append(e.out, 0xAC)
	return e.out
}

// flushJPX empties the encoder with JPEG 2000 default termination (ISO/IEC 15444-1 Annex D.4.1).
func (e *mqEncoder) flushJPX() []byte {
	temp := e.c + e.a
	e.c |= 0xFFFF
	if e.c >= temp {
		e.c -= 0x8000
	}
	e.c <<= uint(e.ct)
	e.byteOut()
	e.c <<= uint(e.ct)
	e.byteOut()
	if len(e.out) > 0 && e.out[len(e.out)-1] == 0xFF {
		e.out = e.out[:len(e.out)-1]
	}
	return e.out
}
