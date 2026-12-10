package gopdf

// MQ arithmetic encoder shared by JBIG2 (ITU-T T.88 Annex E) and JPEG 2000
// (ISO/IEC 15444-1 Annex C).
type mqEncoder struct {
	a, c  uint32
	ct    int
	bp    int
	out   []byte
	first bool
}

func newMQEncoder() *mqEncoder {
	return &mqEncoder{a: 0x8000, ct: 12, bp: -1, first: true}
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

// flush empties the encoder with JBIG2 termination (0xFF 0xAC trailer, ITU-T T.88 Annex E.3.7).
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
