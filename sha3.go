package gopdf

import (
	"crypto"
	"encoding/binary"
	"hash"
	"math/bits"
)

// Pure-Go FIPS 202 SHA-3 (Keccak-f[1600] sponge) implementation for
// ISO/TS 32001:2022 PDF 2.0 digital signatures (SHA3-256, SHA3-384, SHA3-512).
// Zero external dependencies; works on Go 1.22+ without crypto/sha3 stdlib.

func init() {
	if !crypto.SHA3_256.Available() {
		crypto.RegisterHash(crypto.SHA3_256, newSHA3_256)
	}
	if !crypto.SHA3_384.Available() {
		crypto.RegisterHash(crypto.SHA3_384, newSHA3_384)
	}
	if !crypto.SHA3_512.Available() {
		crypto.RegisterHash(crypto.SHA3_512, newSHA3_512)
	}
}

// keccakRC are the 24 FIPS 202 §3.2.5 Iota round constants for Keccak-f[1600].
var keccakRC = [24]uint64{
	0x0000000000000001, 0x0000000000008082, 0x800000000000808a, 0x8000000080008000,
	0x000000000000808b, 0x0000000080000001, 0x8000000080008081, 0x8000000000008009,
	0x000000000000008a, 0x0000000000000088, 0x0000000080008009, 0x000000008000000a,
	0x000000008000808b, 0x800000000000008b, 0x8000000000008089, 0x8000000000008003,
	0x8000000000008002, 0x8000000000000080, 0x000000000000800a, 0x800000008000000a,
	0x8000000080008081, 0x8000000000008080, 0x0000000080000001, 0x8000000080008008,
}

func keccakF1600(a *[25]uint64) {
	var c, d [5]uint64
	for r := 0; r < 24; r++ {
		// Theta
		for x := 0; x < 5; x++ {
			c[x] = a[x] ^ a[x+5] ^ a[x+10] ^ a[x+15] ^ a[x+20]
		}
		for x := 0; x < 5; x++ {
			d[x] = c[(x+4)%5] ^ bits.RotateLeft64(c[(x+1)%5], 1)
		}
		for x := 0; x < 5; x++ {
			dx := d[x]
			a[x] ^= dx
			a[x+5] ^= dx
			a[x+10] ^= dx
			a[x+15] ^= dx
			a[x+20] ^= dx
		}
		// Rho & Pi
		x, y := 1, 0
		cur := a[1]
		for t := 0; t < 24; t++ {
			nx, ny := y, (2*x+3*y)%5
			rot := ((t + 1) * (t + 2) / 2) % 64
			idx := nx + 5*ny
			tmp := a[idx]
			a[idx] = bits.RotateLeft64(cur, rot)
			cur = tmp
			x, y = nx, ny
		}
		// Chi
		for row := 0; row < 25; row += 5 {
			b0, b1, b2, b3, b4 := a[row], a[row+1], a[row+2], a[row+3], a[row+4]
			a[row] = b0 ^ ((^b1) & b2)
			a[row+1] = b1 ^ ((^b2) & b3)
			a[row+2] = b2 ^ ((^b3) & b4)
			a[row+3] = b3 ^ ((^b4) & b0)
			a[row+4] = b4 ^ ((^b0) & b1)
		}
		// Iota
		a[0] ^= keccakRC[r]
	}
}

type sha3State struct {
	a         [25]uint64
	buf       [144]byte // max rate is 136 bytes (SHA3-256)
	pos       int
	rate      int
	outputLen int
}

func newSHA3_256() hash.Hash { return &sha3State{rate: 136, outputLen: 32} }
func newSHA3_384() hash.Hash { return &sha3State{rate: 104, outputLen: 48} }
func newSHA3_512() hash.Hash { return &sha3State{rate: 72, outputLen: 64} }

func sumSHA3_256(data []byte) []byte {
	h := newSHA3_256()
	h.Write(data)
	return h.Sum(nil)
}

func sumSHA3_384(data []byte) []byte {
	h := newSHA3_384()
	h.Write(data)
	return h.Sum(nil)
}

func sumSHA3_512(data []byte) []byte {
	h := newSHA3_512()
	h.Write(data)
	return h.Sum(nil)
}

func (s *sha3State) Size() int      { return s.outputLen }
func (s *sha3State) BlockSize() int { return s.rate }

func (s *sha3State) Reset() {
	s.a = [25]uint64{}
	s.pos = 0
}

func (s *sha3State) absorbBlock(block []byte) {
	lanes := s.rate / 8
	for i := 0; i < lanes; i++ {
		s.a[i] ^= binary.LittleEndian.Uint64(block[i*8:])
	}
	keccakF1600(&s.a)
}

func (s *sha3State) Write(p []byte) (int, error) {
	n := len(p)
	if s.pos > 0 {
		take := s.rate - s.pos
		if take > len(p) {
			take = len(p)
		}
		copy(s.buf[s.pos:], p[:take])
		s.pos += take
		p = p[take:]
		if s.pos == s.rate {
			s.absorbBlock(s.buf[:s.rate])
			s.pos = 0
		}
	}
	for len(p) >= s.rate {
		s.absorbBlock(p[:s.rate])
		p = p[s.rate:]
	}
	if len(p) > 0 {
		copy(s.buf[:], p)
		s.pos = len(p)
	}
	return n, nil
}

func (s *sha3State) Sum(in []byte) []byte {
	// Work on a value copy so Sum does not mutate the running hash state.
	d := *s
	for i := d.pos; i < d.rate; i++ {
		d.buf[i] = 0
	}
	// FIPS 202 SHA-3 domain separation (01) + pad10*1 => 0x06 ... 0x80.
	d.buf[d.pos] ^= 0x06
	d.buf[d.rate-1] ^= 0x80
	d.absorbBlock(d.buf[:d.rate])

	var out [64]byte
	for i := 0; i < d.outputLen/8; i++ {
		binary.LittleEndian.PutUint64(out[i*8:], d.a[i])
	}
	return append(in, out[:d.outputLen]...)
}

func isSHA3Hash(h crypto.Hash) bool {
	return h == crypto.SHA3_256 || h == crypto.SHA3_384 || h == crypto.SHA3_512
}

// shake256 computes a FIPS 202 SHAKE256 XOF output of outLen bytes over parts
// (rate = 136 bytes, domain separation byte 0x1F + pad10*1 0x80).
func shake256(outLen int, parts ...[]byte) []byte {
	s := newSHAKE256(outLen)
	for _, p := range parts {
		s.Write(p)
	}
	return s.Sum(nil)
}

type shake256State struct {
	a         [25]uint64
	buf       [136]byte
	pos       int
	outputLen int
}

func newSHAKE256(outLen int) hash.Hash {
	return &shake256State{outputLen: outLen}
}

// newSHAKE256_64 returns a 64-byte fixed-output SHAKE256 hash.Hash as required
// for Ed448 CMS SignedData per RFC 8419 §3.1 and ISO/TS 32002:2022.
func newSHAKE256_64() hash.Hash {
	return &shake256State{outputLen: 64}
}

func (s *shake256State) Size() int      { return s.outputLen }
func (s *shake256State) BlockSize() int { return 136 }

func (s *shake256State) Reset() {
	s.a = [25]uint64{}
	s.pos = 0
}

func (s *shake256State) absorbBlock(block []byte) {
	for i := 0; i < 17; i++ {
		s.a[i] ^= binary.LittleEndian.Uint64(block[i*8:])
	}
	keccakF1600(&s.a)
}

func (s *shake256State) Write(p []byte) (int, error) {
	n := len(p)
	const rate = 136
	if s.pos > 0 {
		take := rate - s.pos
		if take > len(p) {
			take = len(p)
		}
		copy(s.buf[s.pos:], p[:take])
		s.pos += take
		p = p[take:]
		if s.pos == rate {
			s.absorbBlock(s.buf[:])
			s.pos = 0
		}
	}
	for len(p) >= rate {
		s.absorbBlock(p[:rate])
		p = p[rate:]
	}
	if len(p) > 0 {
		copy(s.buf[:], p)
		s.pos = len(p)
	}
	return n, nil
}

func (s *shake256State) Sum(in []byte) []byte {
	d := *s
	const rate = 136
	for i := d.pos; i < rate; i++ {
		d.buf[i] = 0
	}
	// FIPS 202 SHAKE domain separation (1111) + pad10*1 => 0x1F ... 0x80.
	d.buf[d.pos] ^= 0x1F
	d.buf[rate-1] ^= 0x80
	d.absorbBlock(d.buf[:])

	out := make([]byte, 0, d.outputLen)
	for len(out) < d.outputLen {
		var block [rate]byte
		for i := 0; i < 17; i++ {
			binary.LittleEndian.PutUint64(block[i*8:], d.a[i])
		}
		need := d.outputLen - len(out)
		if need > rate {
			need = rate
		}
		out = append(out, block[:need]...)
		if len(out) < d.outputLen {
			keccakF1600(&d.a)
		}
	}
	return append(in, out...)
}
