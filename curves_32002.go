package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"
)

// Pure-Go ISO/TS 32002:2022 elliptic curve cryptography for PDF 2.0 digital
// signatures:
//   - secp256k1 (SEC 2, OID 1.3.132.0.10)
//   - brainpoolP256r1, brainpoolP384r1, brainpoolP512r1 (RFC 5639)
//   - Ed448 (RFC 8032 §5.2, OID 1.3.101.113, SHAKE256 per RFC 8419)
//
// Zero third-party dependencies; implemented directly on math/big and sha3.go.

// ISO32002Curve identifies an ISO/TS 32002:2022 elliptic curve.
type ISO32002Curve int

const (
	// CurveSecp256k1 is the SEC 2 Koblitz curve secp256k1 (OID 1.3.132.0.10).
	CurveSecp256k1 ISO32002Curve = iota + 1
	// CurveBrainpoolP256r1 is RFC 5639 brainpoolP256r1 (OID 1.3.36.3.3.2.8.1.1.7).
	CurveBrainpoolP256r1
	// CurveBrainpoolP384r1 is RFC 5639 brainpoolP384r1 (OID 1.3.36.3.3.2.8.1.1.11).
	CurveBrainpoolP384r1
	// CurveBrainpoolP512r1 is RFC 5639 brainpoolP512r1 (OID 1.3.36.3.3.2.8.1.1.13).
	CurveBrainpoolP512r1
	// CurveEd448 is RFC 8032 Ed448 over Edwards448 (OID 1.3.101.113).
	CurveEd448
)

var (
	oidEd448           = asn1.ObjectIdentifier{1, 3, 101, 113}
	oidSHAKE256        = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 12}
	oidSecp256k1       = asn1.ObjectIdentifier{1, 3, 132, 0, 10}
	oidBrainpoolP256r1 = asn1.ObjectIdentifier{1, 3, 36, 3, 3, 2, 8, 1, 1, 7}
	oidBrainpoolP384r1 = asn1.ObjectIdentifier{1, 3, 36, 3, 3, 2, 8, 1, 1, 11}
	oidBrainpoolP512r1 = asn1.ObjectIdentifier{1, 3, 36, 3, 3, 2, 8, 1, 1, 13}
)

// shortWeierstrassCurve defines y^2 = x^3 + A*x + B (mod P) of prime order N.
type shortWeierstrassCurve struct {
	oid       asn1.ObjectIdentifier
	bitSize   int
	P, A, B   *big.Int
	Gx, Gy, N *big.Int
}

func mustHexBig(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 16)
	if !ok {
		panic("gopdf: invalid curve hex constant: " + s)
	}
	return v
}

var (
	swSecp256k1 = &shortWeierstrassCurve{
		oid:     oidSecp256k1,
		bitSize: 256,
		P:       mustHexBig("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f"),
		A:       big.NewInt(0),
		B:       big.NewInt(7),
		Gx:      mustHexBig("79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"),
		Gy:      mustHexBig("483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8"),
		N:       mustHexBig("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141"),
	}
	swBrainpoolP256r1 = &shortWeierstrassCurve{
		oid:     oidBrainpoolP256r1,
		bitSize: 256,
		P:       mustHexBig("a9fb57dba1eea9bc3e660a909d838d726e3bf623d52620282013481d1f6e5377"),
		A:       mustHexBig("7d5a0975fc2c3057eef67530417affe7fb8055c126dc5c6ce94a4b44f330b5d9"),
		B:       mustHexBig("26dc5c6ce94a4b44f330b5d9bbd77cbf958416295cf7e1ce6bccdc18ff8c07b6"),
		Gx:      mustHexBig("8bd2aeb9cb7e57cb2c4b482ffc81b7afb9de27e1e3bd23c23a4453bd9ace3262"),
		Gy:      mustHexBig("547ef835c3dac4fd97f8461a14611dc9c27745132ded8e545c1d54c72f046997"),
		N:       mustHexBig("a9fb57dba1eea9bc3e660a909d838d718c397aa3b561a6f7901e0e82974856a7"),
	}
	swBrainpoolP384r1 = &shortWeierstrassCurve{
		oid:     oidBrainpoolP384r1,
		bitSize: 384,
		P:       mustHexBig("8cb91e82a3386d280f5d6f7e50e641df152f7109ed5456b412b1da197fb71123acd3a729901d1a71874700133107ec53"),
		A:       mustHexBig("7bc382c63d8c150c3c72080ace05afa0c2bea28e4fb22787139165efba91f90f8aa5814a503ad4eb04a8c7dd22ce2826"),
		B:       mustHexBig("04a8c7dd22ce28268b39b55416f0447c2fb77de107dcd2a62e880ea53eeb62d57cb4390295dbc9943ab78696fa504c11"),
		Gx:      mustHexBig("1d1c64f068cf45ffa2a63a81b7c13f6b8847a3e77ef14fe3db7fcafe0cbd10e8e826e03436d646aaef87b2e247d4af1e"),
		Gy:      mustHexBig("8abe1d7520f9c2a45cb1eb8e95cfd55262b70b29feec5864e19c054ff99129280e4646217791811142820341263c5315"),
		N:       mustHexBig("8cb91e82a3386d280f5d6f7e50e641df152f7109ed5456b31f166e6cac0425a7cf3ab6af6b7fc3103b883202e9046565"),
	}
	swBrainpoolP512r1 = &shortWeierstrassCurve{
		oid:     oidBrainpoolP512r1,
		bitSize: 512,
		P:       mustHexBig("aadd9db8dbe9c48b3fd4e6ae33c9fc07cb308db3b3c9d20ed6639cca703308717d4d9b009bc66842aecda12ae6a380e62881ff2f2d82c68528aa6056583a48f3"),
		A:       mustHexBig("7830a3318b603b89e2327145ac234cc594cbdd8d3df91610a83441caea9863bc2ded5d5aa8253aa10a2ef1c98b9ac8b57f1117a72bf2c7b9e7c1ac4d77fc94ca"),
		B:       mustHexBig("3df91610a83441caea9863bc2ded5d5aa8253aa10a2ef1c98b9ac8b57f1117a72bf2c7b9e7c1ac4d77fc94cadc083e67984050b75ebae5dd2809bd638016f723"),
		Gx:      mustHexBig("81aee4bdd82ed9645a21322e9c4c6a9385ed9f70b5d916c1b43b62eef4d0098eff3b1f78e2d0d48d50d1687b93b97d5f7c6d5047406a5e688b352209bcb9f822"),
		Gy:      mustHexBig("7dde385d566332ecc0eabfa9cf7822fdf209f70024a57b1aa000c55b881f8111b2dcde494a5f485e5bca4bd88a2763aed1ca2b2fa8f0540678cd1e0f3ad80892"),
		N:       mustHexBig("aadd9db8dbe9c48b3fd4e6ae33c9fc07cb308db3b3c9d20ed6639cca70330870553e5c414ca92619418661197fac10471db1d381085ddaddb58796829ca90069"),
	}

	// RFC 8032 §5.2 Ed448 constants (x^2 + y^2 = 1 + d*x^2*y^2 mod p, d = -39081).
	ed448P      = mustHexBig("fffffffffffffffffffffffffffffffffffffffffffffffffffffffeffffffffffffffffffffffffffffffffffffffffffffffffffffffff")
	ed448L      = mustHexBig("3fffffffffffffffffffffffffffffffffffffffffffffffffffffff7cca23e9c44edb49aed63690216cc2728dc58f552378c292ab5844f3")
	ed448Bx     = mustHexBig("4f1970c66bed0ded221d15a622bf36da9e146570470f1767ea6de324a3d3a46412ae1af72ab66511433b80e18b00938e2626a82bc70cc05e")
	ed448By     = mustHexBig("693f46716eb6bc248876203756c9c7624bea73736ca3984087789c1e05a0c2d73ad3ff1ce67c39c4fdbd132c4ed7c8ad9808795bf230fa14")
	ed448D      = new(big.Int).Sub(ed448P, big.NewInt(39081))
	ed448P1Div4 = new(big.Int).Rsh(new(big.Int).Add(ed448P, big.NewInt(1)), 2)
)

func swCurveFor(c ISO32002Curve) *shortWeierstrassCurve {
	switch c {
	case CurveSecp256k1:
		return swSecp256k1
	case CurveBrainpoolP256r1:
		return swBrainpoolP256r1
	case CurveBrainpoolP384r1:
		return swBrainpoolP384r1
	case CurveBrainpoolP512r1:
		return swBrainpoolP512r1
	default:
		return nil
	}
}

func (c *shortWeierstrassCurve) byteLen() int { return (c.bitSize + 7) / 8 }

func (c *shortWeierstrassCurve) modP(v *big.Int) *big.Int {
	r := new(big.Int).Mod(v, c.P)
	if r.Sign() < 0 {
		r.Add(r, c.P)
	}
	return r
}

func (c *shortWeierstrassCurve) isOnCurve(x, y *big.Int) bool {
	if x == nil || y == nil || x.Sign() < 0 || y.Sign() < 0 || x.Cmp(c.P) >= 0 || y.Cmp(c.P) >= 0 {
		return false
	}
	y2 := c.modP(new(big.Int).Mul(y, y))
	x3 := c.modP(new(big.Int).Mul(new(big.Int).Mul(x, x), x))
	ax := c.modP(new(big.Int).Mul(c.A, x))
	rhs := c.modP(new(big.Int).Add(new(big.Int).Add(x3, ax), c.B))
	return y2.Cmp(rhs) == 0
}

func (c *shortWeierstrassCurve) add(x1, y1, x2, y2 *big.Int) (*big.Int, *big.Int) {
	if x1 == nil || y1 == nil {
		return x2, y2
	}
	if x2 == nil || y2 == nil {
		return x1, y1
	}
	if x1.Cmp(x2) == 0 {
		if c.modP(new(big.Int).Add(y1, y2)).Sign() == 0 {
			return nil, nil // point at infinity
		}
		return c.double(x1, y1)
	}
	dy := c.modP(new(big.Int).Sub(y2, y1))
	dx := c.modP(new(big.Int).Sub(x2, x1))
	inv := new(big.Int).ModInverse(dx, c.P)
	if inv == nil {
		return nil, nil
	}
	lam := c.modP(new(big.Int).Mul(dy, inv))
	x3 := c.modP(new(big.Int).Sub(new(big.Int).Sub(new(big.Int).Mul(lam, lam), x1), x2))
	y3 := c.modP(new(big.Int).Sub(new(big.Int).Mul(lam, new(big.Int).Sub(x1, x3)), y1))
	return x3, y3
}

func (c *shortWeierstrassCurve) double(x1, y1 *big.Int) (*big.Int, *big.Int) {
	if x1 == nil || y1 == nil || y1.Sign() == 0 {
		return nil, nil
	}
	x1sq := new(big.Int).Mul(x1, x1)
	num := c.modP(new(big.Int).Add(new(big.Int).Mul(big.NewInt(3), x1sq), c.A))
	den := c.modP(new(big.Int).Lsh(y1, 1))
	inv := new(big.Int).ModInverse(den, c.P)
	if inv == nil {
		return nil, nil
	}
	lam := c.modP(new(big.Int).Mul(num, inv))
	x3 := c.modP(new(big.Int).Sub(new(big.Int).Mul(lam, lam), new(big.Int).Lsh(x1, 1)))
	y3 := c.modP(new(big.Int).Sub(new(big.Int).Mul(lam, new(big.Int).Sub(x1, x3)), y1))
	return x3, y3
}

func (c *shortWeierstrassCurve) scalarMult(bx, by, k *big.Int) (*big.Int, *big.Int) {
	var rx, ry *big.Int
	qx, qy := new(big.Int).Set(bx), new(big.Int).Set(by)
	for i := 0; i < k.BitLen(); i++ {
		if k.Bit(i) == 1 {
			rx, ry = c.add(rx, ry, qx, qy)
		}
		qx, qy = c.double(qx, qy)
	}
	return rx, ry
}

func (c *shortWeierstrassCurve) hashToInt(digest []byte) *big.Int {
	orderBits := c.N.BitLen()
	orderBytes := (orderBits + 7) / 8
	if len(digest) > orderBytes {
		digest = digest[:orderBytes]
	}
	e := new(big.Int).SetBytes(digest)
	if excess := len(digest)*8 - orderBits; excess > 0 {
		e.Rsh(e, uint(excess))
	}
	return e
}

func (c *shortWeierstrassCurve) signECDSA(rng io.Reader, d *big.Int, digest []byte) ([]byte, error) {
	if rng == nil {
		rng = rand.Reader
	}
	e := c.hashToInt(digest)
	nMinus1 := new(big.Int).Sub(c.N, big.NewInt(1))
	for tries := 0; tries < 64; tries++ {
		k, err := rand.Int(rng, nMinus1)
		if err != nil {
			return nil, err
		}
		k.Add(k, big.NewInt(1))
		rx, _ := c.scalarMult(c.Gx, c.Gy, k)
		if rx == nil {
			continue
		}
		r := new(big.Int).Mod(rx, c.N)
		if r.Sign() == 0 {
			continue
		}
		kInv := new(big.Int).ModInverse(k, c.N)
		if kInv == nil {
			continue
		}
		s := new(big.Int).Mul(r, d)
		s.Add(s, e)
		s.Mul(s, kInv)
		s.Mod(s, c.N)
		if s.Sign() == 0 {
			continue
		}
		return asn1.Marshal(struct{ R, S *big.Int }{R: r, S: s})
	}
	return nil, errors.New("gopdf: ISO/TS 32002 ECDSA signing failed to find nonce")
}

func (c *shortWeierstrassCurve) verifyECDSA(px, py *big.Int, digest, sig []byte) bool {
	if !c.isOnCurve(px, py) {
		return false
	}
	var rs struct{ R, S *big.Int }
	if rest, err := asn1.Unmarshal(sig, &rs); err != nil || len(rest) != 0 {
		return false
	}
	if rs.R == nil || rs.S == nil || rs.R.Sign() <= 0 || rs.S.Sign() <= 0 ||
		rs.R.Cmp(c.N) >= 0 || rs.S.Cmp(c.N) >= 0 {
		return false
	}
	e := c.hashToInt(digest)
	w := new(big.Int).ModInverse(rs.S, c.N)
	if w == nil {
		return false
	}
	u1 := new(big.Int).Mod(new(big.Int).Mul(e, w), c.N)
	u2 := new(big.Int).Mod(new(big.Int).Mul(rs.R, w), c.N)
	x1, y1 := c.scalarMult(c.Gx, c.Gy, u1)
	x2, y2 := c.scalarMult(px, py, u2)
	rx, _ := c.add(x1, y1, x2, y2)
	if rx == nil {
		return false
	}
	return new(big.Int).Mod(rx, c.N).Cmp(rs.R) == 0
}

func (c *shortWeierstrassCurve) marshalPoint(x, y *big.Int) []byte {
	n := c.byteLen()
	out := make([]byte, 1+2*n)
	out[0] = 0x04
	xb, yb := x.Bytes(), y.Bytes()
	copy(out[1+n-len(xb):1+n], xb)
	copy(out[1+2*n-len(yb):1+2*n], yb)
	return out
}

func (c *shortWeierstrassCurve) unmarshalPoint(raw []byte) (*big.Int, *big.Int, bool) {
	n := c.byteLen()
	if len(raw) == 1+2*n && raw[0] == 0x04 {
		x := new(big.Int).SetBytes(raw[1 : 1+n])
		y := new(big.Int).SetBytes(raw[1+n:])
		return x, y, c.isOnCurve(x, y)
	}
	if len(raw) == 1+n && (raw[0] == 0x02 || raw[0] == 0x03) {
		x := new(big.Int).SetBytes(raw[1:])
		if x.Cmp(c.P) >= 0 {
			return nil, nil, false
		}
		x3 := c.modP(new(big.Int).Mul(new(big.Int).Mul(x, x), x))
		rhs := c.modP(new(big.Int).Add(new(big.Int).Add(x3, c.modP(new(big.Int).Mul(c.A, x))), c.B))
		y := new(big.Int).ModSqrt(rhs, c.P)
		if y == nil {
			return nil, nil, false
		}
		wantOdd := raw[0] == 0x03
		if (y.Bit(0) == 1) != wantOdd {
			y.Sub(c.P, y)
		}
		return x, y, c.isOnCurve(x, y)
	}
	return nil, nil, false
}

// --- RFC 8032 §5.2 Ed448 pure-Go implementation ---

var ed448Dom4 = []byte("SigEd448\x00\x00")

func ed448Mod(v *big.Int) *big.Int {
	r := new(big.Int).Mod(v, ed448P)
	if r.Sign() < 0 {
		r.Add(r, ed448P)
	}
	return r
}

func ed448Add(x1, y1, x2, y2 *big.Int) (*big.Int, *big.Int) {
	// Untwisted Edwards addition law:
	// x3 = (x1*y2 + y1*x2) / (1 + d*x1*x2*y1*y2)
	// y3 = (y1*y2 - x1*x2) / (1 - d*x1*x2*y1*y2)
	x1y2 := ed448Mod(new(big.Int).Mul(x1, y2))
	y1x2 := ed448Mod(new(big.Int).Mul(y1, x2))
	y1y2 := ed448Mod(new(big.Int).Mul(y1, y2))
	x1x2 := ed448Mod(new(big.Int).Mul(x1, x2))
	dxxyy := ed448Mod(new(big.Int).Mul(ed448D, ed448Mod(new(big.Int).Mul(x1x2, y1y2))))
	denX := ed448Mod(new(big.Int).Add(big.NewInt(1), dxxyy))
	denY := ed448Mod(new(big.Int).Sub(big.NewInt(1), dxxyy))
	invX := new(big.Int).ModInverse(denX, ed448P)
	invY := new(big.Int).ModInverse(denY, ed448P)
	x3 := ed448Mod(new(big.Int).Mul(new(big.Int).Add(x1y2, y1x2), invX))
	y3 := ed448Mod(new(big.Int).Mul(new(big.Int).Sub(y1y2, x1x2), invY))
	return x3, y3
}

func ed448ScalarMult(bx, by, k *big.Int) (*big.Int, *big.Int) {
	rx, ry := big.NewInt(0), big.NewInt(1)
	qx, qy := new(big.Int).Set(bx), new(big.Int).Set(by)
	for i := 0; i < k.BitLen(); i++ {
		if k.Bit(i) == 1 {
			rx, ry = ed448Add(rx, ry, qx, qy)
		}
		qx, qy = ed448Add(qx, qy, qx, qy)
	}
	return rx, ry
}

func bigFromLE(b []byte) *big.Int {
	rev := make([]byte, len(b))
	for i := range b {
		rev[len(b)-1-i] = b[i]
	}
	return new(big.Int).SetBytes(rev)
}

func bigToLE(v *big.Int, n int) []byte {
	out := make([]byte, n)
	be := v.Bytes()
	for i := 0; i < len(be) && i < n; i++ {
		out[i] = be[len(be)-1-i]
	}
	return out
}

func ed448EncodePoint(x, y *big.Int) []byte {
	out := bigToLE(y, 57)
	if x.Bit(0) == 1 {
		out[56] |= 0x80
	}
	return out
}

func ed448DecodePoint(enc []byte) (*big.Int, *big.Int, bool) {
	if len(enc) != 57 {
		return nil, nil, false
	}
	sign := (enc[56] & 0x80) != 0
	yBytes := append([]byte(nil), enc...)
	yBytes[56] &^= 0x80
	y := bigFromLE(yBytes)
	if y.Cmp(ed448P) >= 0 {
		return nil, nil, false
	}
	// x^2 = (y^2 - 1) / (d*y^2 - 1) mod p
	y2 := ed448Mod(new(big.Int).Mul(y, y))
	num := ed448Mod(new(big.Int).Sub(y2, big.NewInt(1)))
	den := ed448Mod(new(big.Int).Sub(ed448Mod(new(big.Int).Mul(ed448D, y2)), big.NewInt(1)))
	inv := new(big.Int).ModInverse(den, ed448P)
	if inv == nil {
		return nil, nil, false
	}
	x2 := ed448Mod(new(big.Int).Mul(num, inv))
	if x2.Sign() == 0 {
		if sign {
			return nil, nil, false
		}
		return big.NewInt(0), y, true
	}
	// p = 3 mod 4 => sqrt(x2) = x2^((p+1)/4) mod p
	x := new(big.Int).Exp(x2, ed448P1Div4, ed448P)
	if ed448Mod(new(big.Int).Mul(x, x)).Cmp(x2) != 0 {
		return nil, nil, false
	}
	if (x.Bit(0) == 1) != sign {
		x.Sub(ed448P, x)
	}
	return x, y, true
}

func ed448ExpandSeed(seed []byte) (scalar *big.Int, prefix, pub []byte) {
	h := shake256(114, seed)
	h[0] &= 0xFC
	h[55] |= 0x80
	h[56] = 0
	scalar = bigFromLE(h[:57])
	prefix = h[57:114]
	ax, ay := ed448ScalarMult(ed448Bx, ed448By, scalar)
	pub = ed448EncodePoint(ax, ay)
	return scalar, prefix, pub
}

func ed448Sign(seed, msg []byte) []byte {
	s, prefix, pub := ed448ExpandSeed(seed)
	r := new(big.Int).Mod(bigFromLE(shake256(114, ed448Dom4, prefix, msg)), ed448L)
	rx, ry := ed448ScalarMult(ed448Bx, ed448By, r)
	rEnc := ed448EncodePoint(rx, ry)
	k := new(big.Int).Mod(bigFromLE(shake256(114, ed448Dom4, rEnc, pub, msg)), ed448L)
	S := new(big.Int).Mod(new(big.Int).Add(r, new(big.Int).Mul(k, s)), ed448L)
	out := make([]byte, 114)
	copy(out[:57], rEnc)
	copy(out[57:], bigToLE(S, 57))
	return out
}

func ed448Verify(pub, msg, sig []byte) bool {
	if len(pub) != 57 || len(sig) != 114 {
		return false
	}
	ax, ay, ok := ed448DecodePoint(pub)
	if !ok {
		return false
	}
	rx, ry, ok := ed448DecodePoint(sig[:57])
	if !ok {
		return false
	}
	S := bigFromLE(sig[57:])
	if S.Cmp(ed448L) >= 0 {
		return false
	}
	k := new(big.Int).Mod(bigFromLE(shake256(114, ed448Dom4, sig[:57], pub, msg)), ed448L)
	lhsX, lhsY := ed448ScalarMult(ed448Bx, ed448By, S)
	kaX, kaY := ed448ScalarMult(ax, ay, k)
	rhsX, rhsY := ed448Add(rx, ry, kaX, kaY)
	return lhsX.Cmp(rhsX) == 0 && lhsY.Cmp(rhsY) == 0
}

// --- Public API for ISO/TS 32002 keys & certificates ---

// ISO32002PublicKey holds a public key on an ISO/TS 32002:2022 elliptic curve.
type ISO32002PublicKey struct {
	Curve ISO32002Curve
	X, Y  *big.Int
	Raw   []byte
}

// Verify checks sig over digest (for secp256k1/Brainpool ECDSA) or msg (for Ed448).
func (p ISO32002PublicKey) Verify(digestOrMsg, sig []byte) bool {
	if p.Curve == CurveEd448 {
		return ed448Verify(p.Raw, digestOrMsg, sig)
	}
	c := swCurveFor(p.Curve)
	if c == nil {
		return false
	}
	return c.verifyECDSA(p.X, p.Y, digestOrMsg, sig)
}

// ISO32002Key implements crypto.Signer for ISO/TS 32002:2022 curves so it can
// be passed directly to SignOptions.Key.
type ISO32002Key struct {
	Curve ISO32002Curve
	D     *big.Int
	Seed  []byte
	Pub   ISO32002PublicKey
}

// GenerateISO32002Key generates a fresh key pair on the requested ISO/TS 32002
// elliptic curve (secp256k1, Brainpool P256r1/P384r1/P512r1, or Ed448).
func GenerateISO32002Key(curve ISO32002Curve) (*ISO32002Key, error) {
	if curve == CurveEd448 {
		seed := make([]byte, 57)
		if _, err := rand.Read(seed); err != nil {
			return nil, err
		}
		_, _, pub := ed448ExpandSeed(seed)
		return &ISO32002Key{
			Curve: CurveEd448,
			Seed:  seed,
			Pub:   ISO32002PublicKey{Curve: CurveEd448, Raw: pub},
		}, nil
	}
	c := swCurveFor(curve)
	if c == nil {
		return nil, fmt.Errorf("gopdf: unsupported ISO/TS 32002 curve %d", curve)
	}
	nMinus1 := new(big.Int).Sub(c.N, big.NewInt(1))
	d, err := rand.Int(rand.Reader, nMinus1)
	if err != nil {
		return nil, err
	}
	d.Add(d, big.NewInt(1))
	x, y := c.scalarMult(c.Gx, c.Gy, d)
	return &ISO32002Key{
		Curve: curve,
		D:     d,
		Pub: ISO32002PublicKey{
			Curve: curve,
			X:     x,
			Y:     y,
			Raw:   c.marshalPoint(x, y),
		},
	}, nil
}

// Public returns the corresponding ISO32002PublicKey.
func (k *ISO32002Key) Public() crypto.PublicKey {
	return k.Pub
}

// Sign signs digest (ECDSA) or msg (Ed448) using k.
func (k *ISO32002Key) Sign(rng io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	if k.Curve == CurveEd448 {
		return ed448Sign(k.Seed, digest), nil
	}
	c := swCurveFor(k.Curve)
	if c == nil {
		return nil, fmt.Errorf("gopdf: unsupported ISO/TS 32002 curve %d", k.Curve)
	}
	return c.signECDSA(rng, k.D, digest)
}

func (p ISO32002PublicKey) marshalSPKI() ([]byte, error) {
	type spkiStruct struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if p.Curve == CurveEd448 {
		return asn1.Marshal(spkiStruct{
			Algorithm: pkix.AlgorithmIdentifier{Algorithm: oidEd448},
			PublicKey: asn1.BitString{Bytes: p.Raw, BitLength: len(p.Raw) * 8},
		})
	}
	c := swCurveFor(p.Curve)
	if c == nil {
		return nil, fmt.Errorf("gopdf: unsupported ISO/TS 32002 curve %d", p.Curve)
	}
	paramBytes, err := asn1.Marshal(c.oid)
	if err != nil {
		return nil, err
	}
	raw := p.Raw
	if len(raw) == 0 {
		raw = c.marshalPoint(p.X, p.Y)
	}
	return asn1.Marshal(spkiStruct{
		Algorithm: pkix.AlgorithmIdentifier{
			Algorithm:  oidECPublicKey,
			Parameters: asn1.RawValue{FullBytes: paramBytes},
		},
		PublicKey: asn1.BitString{Bytes: raw, BitLength: len(raw) * 8},
	})
}

// parseISO32002PublicKey extracts an ISO/TS 32002 public key (secp256k1,
// Brainpool P256r1/P384r1/P512r1, or Ed448) from a DER SubjectPublicKeyInfo.
func parseISO32002PublicKey(spkiDER []byte) (*ISO32002PublicKey, bool) {
	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(spkiDER, &spki); err != nil {
		return nil, false
	}
	if spki.Algorithm.Algorithm.Equal(oidEd448) {
		if len(spki.PublicKey.Bytes) != 57 {
			return nil, false
		}
		return &ISO32002PublicKey{Curve: CurveEd448, Raw: append([]byte(nil), spki.PublicKey.Bytes...)}, true
	}
	if spki.Algorithm.Algorithm.Equal(oidECPublicKey) {
		var curveOID asn1.ObjectIdentifier
		if _, err := asn1.Unmarshal(spki.Algorithm.Parameters.FullBytes, &curveOID); err != nil {
			return nil, false
		}
		var curve ISO32002Curve
		switch {
		case curveOID.Equal(oidSecp256k1):
			curve = CurveSecp256k1
		case curveOID.Equal(oidBrainpoolP256r1):
			curve = CurveBrainpoolP256r1
		case curveOID.Equal(oidBrainpoolP384r1):
			curve = CurveBrainpoolP384r1
		case curveOID.Equal(oidBrainpoolP512r1):
			curve = CurveBrainpoolP512r1
		default:
			return nil, false
		}
		sw := swCurveFor(curve)
		x, y, ok := sw.unmarshalPoint(spki.PublicKey.Bytes)
		if !ok {
			return nil, false
		}
		return &ISO32002PublicKey{
			Curve: curve,
			X:     x,
			Y:     y,
			Raw:   append([]byte(nil), spki.PublicKey.Bytes...),
		}, true
	}
	return nil, false
}

// BuildISO32002Certificate builds a valid X.509 v3 certificate carrying key's
// ISO/TS 32002 SubjectPublicKeyInfo. When issuer and issuerKey are provided
// (e.g. a standard RSA/ECDSA/Ed25519 CA), the CA signs the certificate so
// standard crypto/x509 chain verification succeeds; when nil, the certificate
// is self-signed with key.
func BuildISO32002Certificate(commonName string, key *ISO32002Key, validFor time.Duration,
	issuer *x509.Certificate, issuerKey crypto.Signer) (*x509.Certificate, error) {
	return buildISO32002CertInternal(commonName, key, validFor, issuer, issuerKey, false)
}

// BuildISO32002CACertificate builds a self-signed X.509 v3 CA certificate
// (BasicConstraints CA:TRUE, KeyUsage keyCertSign|cRLSign|digitalSignature)
// on an ISO/TS 32002 elliptic curve (secp256k1, Brainpool, or Ed448).
func BuildISO32002CACertificate(commonName string, key *ISO32002Key, validFor time.Duration) (*x509.Certificate, error) {
	return buildISO32002CertInternal(commonName, key, validFor, nil, nil, true)
}

func buildISO32002CertInternal(commonName string, key *ISO32002Key, validFor time.Duration,
	issuer *x509.Certificate, issuerKey crypto.Signer, isCA bool) (*x509.Certificate, error) {
	if key == nil {
		return nil, errors.New("gopdf: BuildISO32002Certificate requires a non-nil key")
	}
	if validFor <= 0 {
		validFor = 24 * time.Hour
	}
	spkiBytes, err := key.Pub.marshalSPKI()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	serialBytes := make([]byte, 12)
	if _, err := rand.Read(serialBytes); err != nil {
		return nil, err
	}
	serialBytes[0] &= 0x7F
	serial := new(big.Int).SetBytes(serialBytes)
	if serial.Sign() == 0 {
		serial = big.NewInt(1)
	}
	subjBytes, err := asn1.Marshal(pkix.Name{CommonName: commonName}.ToRDNSequence())
	if err != nil {
		return nil, err
	}
	issuerBytes := subjBytes
	if issuer != nil {
		issuerBytes = issuer.RawSubject
	}

	var sigAlg pkix.AlgorithmIdentifier
	signTBS := func(tbs []byte) ([]byte, error) {
		if issuerKey != nil {
			switch k := issuerKey.(type) {
			case *rsa.PrivateKey:
				h := sha256.Sum256(tbs)
				return rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, h[:])
			case *ecdsa.PrivateKey:
				h := sha256.Sum256(tbs)
				return ecdsa.SignASN1(rand.Reader, k, h[:])
			case ed25519.PrivateKey:
				return ed25519.Sign(k, tbs), nil
			case *ISO32002Key:
				if k.Curve == CurveEd448 {
					return ed448Sign(k.Seed, tbs), nil
				}
				h := sha256.Sum256(tbs)
				return k.Sign(rand.Reader, h[:], crypto.SHA256)
			default:
				h := sha256.Sum256(tbs)
				return issuerKey.Sign(rand.Reader, h[:], crypto.SHA256)
			}
		}
		if key.Curve == CurveEd448 {
			return ed448Sign(key.Seed, tbs), nil
		}
		h := sha256.Sum256(tbs)
		return key.Sign(rand.Reader, h[:], crypto.SHA256)
	}
	if issuerKey != nil {
		switch k := issuerKey.(type) {
		case *rsa.PrivateKey:
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA, Parameters: asn1.NullRawValue}
		case *ecdsa.PrivateKey:
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}
		case ed25519.PrivateKey:
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd25519}
		case *ISO32002Key:
			if k.Curve == CurveEd448 {
				sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd448}
			} else {
				sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}
			}
		default:
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA, Parameters: asn1.NullRawValue}
		}
	} else if key.Curve == CurveEd448 {
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd448}
	} else {
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}
	}

	var exts []pkix.Extension
	if isCA {
		bcVal, _ := asn1.Marshal(struct {
			IsCA bool `asn1:"optional"`
		}{IsCA: true})
		// KeyUsage bit string: digitalSignature(0)=0x80, keyCertSign(5)=0x04, cRLSign(6)=0x02 => 0x86 (1 unused bit).
		kuVal, _ := asn1.Marshal(asn1.BitString{Bytes: []byte{0x86}, BitLength: 7})
		exts = []pkix.Extension{
			{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Critical: true, Value: bcVal},
			{Id: asn1.ObjectIdentifier{2, 5, 29, 15}, Critical: true, Value: kuVal},
		}
	}

	type validity struct {
		NotBefore, NotAfter time.Time
	}
	type tbsCert struct {
		Version      int `asn1:"explicit,tag:0"`
		SerialNumber *big.Int
		Signature    pkix.AlgorithmIdentifier
		Issuer       asn1.RawValue
		Validity     validity
		Subject      asn1.RawValue
		SPKI         asn1.RawValue
		Extensions   []pkix.Extension `asn1:"optional,explicit,tag:3"`
	}
	tbsBytes, err := asn1.Marshal(tbsCert{
		Version:      2, // X.509 v3
		SerialNumber: serial,
		Signature:    sigAlg,
		Issuer:       asn1.RawValue{FullBytes: issuerBytes},
		Validity:     validity{NotBefore: now.Add(-time.Hour), NotAfter: now.Add(validFor)},
		Subject:      asn1.RawValue{FullBytes: subjBytes},
		SPKI:         asn1.RawValue{FullBytes: spkiBytes},
		Extensions:   exts,
	})
	if err != nil {
		return nil, err
	}
	sigVal, err := signTBS(tbsBytes)
	if err != nil {
		return nil, err
	}
	certDER, err := asn1.Marshal(struct {
		TBS       asn1.RawValue
		SigAlg    pkix.AlgorithmIdentifier
		Signature asn1.BitString
	}{
		TBS:       asn1.RawValue{FullBytes: tbsBytes},
		SigAlg:    sigAlg,
		Signature: asn1.BitString{Bytes: sigVal, BitLength: len(sigVal) * 8},
	})
	if err != nil {
		return nil, err
	}
	return parseCertificateCompat(certDER)
}

// parseCertificateCompat parses a DER-encoded X.509 certificate, handling
// ISO/TS 32002 named elliptic curves (secp256k1 and Brainpool
// P256r1/P384r1/P512r1) that Go's standard crypto/x509.ParseCertificate
// rejects with "unsupported elliptic curve", as well as Ed448 SPKIs.
func parseCertificateCompat(certDER []byte) (*x509.Certificate, error) {
	cert, err := x509.ParseCertificate(certDER)
	if err == nil {
		if cert.PublicKey == nil {
			if pub, ok := parseISO32002PublicKey(cert.RawSubjectPublicKeyInfo); ok {
				cert.PublicKey = *pub
			}
		}
		return cert, nil
	}
	var rawCert struct {
		TBS       asn1.RawValue
		SigAlg    pkix.AlgorithmIdentifier
		Signature asn1.BitString
	}
	if _, uerr := asn1.Unmarshal(certDER, &rawCert); uerr != nil ||
		rawCert.TBS.Class != asn1.ClassUniversal || rawCert.TBS.Tag != asn1.TagSequence {
		return nil, err
	}
	rest := rawCert.TBS.Bytes
	var prefix []byte
	var elem asn1.RawValue
	next, uerr := asn1.Unmarshal(rest, &elem)
	if uerr != nil {
		return nil, err
	}
	fieldsToSkip := 5 // serialNumber, signature, issuer, validity, subject
	if elem.Class == asn1.ClassContextSpecific && elem.Tag == 0 {
		prefix = append(prefix, elem.FullBytes...)
		rest = next
	} else {
		prefix = append(prefix, elem.FullBytes...)
		rest = next
		fieldsToSkip = 4
	}
	for i := 0; i < fieldsToSkip; i++ {
		next, uerr = asn1.Unmarshal(rest, &elem)
		if uerr != nil {
			return nil, err
		}
		prefix = append(prefix, elem.FullBytes...)
		rest = next
	}
	var spkiRaw asn1.RawValue
	suffix, uerr := asn1.Unmarshal(rest, &spkiRaw)
	if uerr != nil {
		return nil, err
	}
	isoPub, ok := parseISO32002PublicKey(spkiRaw.FullBytes)
	if !ok {
		return nil, err
	}
	dummySPKI, merr := asn1.Marshal(struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}{
		Algorithm: pkix.AlgorithmIdentifier{Algorithm: oidEd448},
		PublicKey: asn1.BitString{Bytes: isoPub.Raw, BitLength: len(isoPub.Raw) * 8},
	})
	if merr != nil {
		return nil, err
	}
	var tempTBSBody []byte
	tempTBSBody = append(tempTBSBody, prefix...)
	tempTBSBody = append(tempTBSBody, dummySPKI...)
	tempTBSBody = append(tempTBSBody, suffix...)
	tempTBS, merr := asn1.Marshal(asn1.RawValue{
		Class:      asn1.ClassUniversal,
		Tag:        asn1.TagSequence,
		IsCompound: true,
		Bytes:      tempTBSBody,
	})
	if merr != nil {
		return nil, err
	}
	tempCertDER, merr := asn1.Marshal(struct {
		TBS       asn1.RawValue
		SigAlg    pkix.AlgorithmIdentifier
		Signature asn1.BitString
	}{
		TBS:       asn1.RawValue{FullBytes: tempTBS},
		SigAlg:    rawCert.SigAlg,
		Signature: rawCert.Signature,
	})
	if merr != nil {
		return nil, err
	}
	cert, err2 := x509.ParseCertificate(tempCertDER)
	if err2 != nil {
		return nil, err
	}
	cert.Raw = append([]byte(nil), certDER...)
	cert.RawTBSCertificate = append([]byte(nil), rawCert.TBS.FullBytes...)
	cert.RawSubjectPublicKeyInfo = append([]byte(nil), spkiRaw.FullBytes...)
	cert.PublicKey = *isoPub
	return cert, nil
}

func isISO32002CertOrKey(opts SignOptions) bool {
	if _, ok := opts.Key.(*ISO32002Key); ok {
		return true
	}
	if opts.Certificate != nil {
		_, ok := parseISO32002PublicKey(opts.Certificate.RawSubjectPublicKeyInfo)
		return ok
	}
	return false
}

func isEd448Sign(opts SignOptions) bool {
	if k, ok := opts.Key.(*ISO32002Key); ok && k.Curve == CurveEd448 {
		return true
	}
	if opts.Certificate != nil {
		if pub, ok := parseISO32002PublicKey(opts.Certificate.RawSubjectPublicKeyInfo); ok && pub.Curve == CurveEd448 {
			return true
		}
	}
	return false
}

var (
	oidMD2WithRSA     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 2}
	oidMD5WithRSA     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 4}
	oidSHA1WithRSAObs = asn1.ObjectIdentifier{1, 3, 14, 3, 2, 29}
)

func isISO32002Cert(c *x509.Certificate) bool {
	if c == nil {
		return false
	}
	_, ok := parseISO32002PublicKey(c.RawSubjectPublicKeyInfo)
	return ok
}

func isSHA3OrEd448SigAlg(alg pkix.AlgorithmIdentifier) bool {
	oid := alg.Algorithm
	if oid.Equal(oidEd448) ||
		oid.Equal(oidSHA3_256WithRSA) || oid.Equal(oidSHA3_384WithRSA) || oid.Equal(oidSHA3_512WithRSA) ||
		oid.Equal(oidECDSAWithSHA3_256) || oid.Equal(oidECDSAWithSHA3_384) || oid.Equal(oidECDSAWithSHA3_512) {
		return true
	}
	if oid.Equal(oidRSASSAPSS) {
		if h, _, err := parseRSAPSSParams(alg); err == nil && isSHA3Hash(h) {
			return true
		}
	}
	return false
}

func isWeakCertSigAlg(alg pkix.AlgorithmIdentifier) bool {
	oid := alg.Algorithm
	if oid.Equal(oidSHA1WithRSA) || oid.Equal(oidECDSAWithSHA1) ||
		oid.Equal(oidMD2WithRSA) || oid.Equal(oidMD5WithRSA) || oid.Equal(oidSHA1WithRSAObs) {
		return true
	}
	if oid.Equal(oidRSASSAPSS) {
		h, _, err := parseRSAPSSParams(alg)
		if err != nil || h == crypto.SHA1 {
			return true
		}
	}
	return false
}

type rawX509Cert struct {
	TBS       asn1.RawValue
	SigAlg    pkix.AlgorithmIdentifier
	Signature asn1.BitString
}

func parseRawCertAndTBSSigAlg(certDER []byte) (rawX509Cert, pkix.AlgorithmIdentifier, error) {
	var rawCert rawX509Cert
	if rest, err := asn1.Unmarshal(certDER, &rawCert); err != nil || len(rest) != 0 {
		return rawX509Cert{}, pkix.AlgorithmIdentifier{}, errors.New("gopdf: malformed X.509 certificate DER")
	}
	if rawCert.TBS.Class != asn1.ClassUniversal || rawCert.TBS.Tag != asn1.TagSequence {
		return rawX509Cert{}, pkix.AlgorithmIdentifier{}, errors.New("gopdf: malformed TBSCertificate")
	}
	rest := rawCert.TBS.Bytes
	var elem asn1.RawValue
	var err error
	rest, err = asn1.Unmarshal(rest, &elem)
	if err != nil {
		return rawX509Cert{}, pkix.AlgorithmIdentifier{}, err
	}
	// If version [0] EXPLICIT is present, advance past serialNumber next;
	// otherwise elem was already serialNumber (X.509 v1).
	if elem.Class == asn1.ClassContextSpecific && elem.Tag == 0 {
		rest, err = asn1.Unmarshal(rest, &elem)
		if err != nil {
			return rawX509Cert{}, pkix.AlgorithmIdentifier{}, err
		}
	}
	var tbsSigAlg pkix.AlgorithmIdentifier
	if _, err := asn1.Unmarshal(rest, &tbsSigAlg); err != nil {
		return rawX509Cert{}, pkix.AlgorithmIdentifier{}, err
	}
	return rawCert, tbsSigAlg, nil
}

// checkIssuerCAConstraints enforces RFC 5280 §4.2.1.9 (BasicConstraints cA)
// and §4.2.1.3 (KeyUsage keyCertSign) on any certificate signing another cert.
func checkIssuerCAConstraints(issuer *x509.Certificate) error {
	if issuer == nil {
		return errors.New("gopdf: nil issuer certificate")
	}
	if !issuer.BasicConstraintsValid || !issuer.IsCA {
		return x509.ConstraintViolationError{}
	}
	if issuer.KeyUsage != 0 && issuer.KeyUsage&x509.KeyUsageCertSign == 0 {
		return x509.ConstraintViolationError{}
	}
	return nil
}

// verifyCertSignatureCompat verifies child's X.509 certificate signature under
// issuer, enforcing RFC 5280 CA/KeyUsage constraints, TBS/outer signature
// algorithm equality, and rejection of weak (MD5/SHA-1) algorithms, while
// supporting both standard crypto/x509 keys and ISO/TS 32002 curves
// (secp256k1, Brainpool P256r1/P384r1/P512r1, Ed448) as well as SHA-3/PSS.
func verifyCertSignatureCompat(child, issuer *x509.Certificate) error {
	if child == nil || issuer == nil {
		return errors.New("gopdf: nil certificate in chain")
	}
	selfPinned := bytes.Equal(child.Raw, issuer.Raw)
	if !selfPinned {
		if err := checkIssuerCAConstraints(issuer); err != nil {
			return err
		}
	}
	rawCert, tbsSigAlg, err := parseRawCertAndTBSSigAlg(child.Raw)
	if err != nil {
		return err
	}
	if !rawCert.SigAlg.Algorithm.Equal(tbsSigAlg.Algorithm) ||
		!bytes.Equal(rawCert.SigAlg.Parameters.FullBytes, tbsSigAlg.Parameters.FullBytes) {
		return errors.New("gopdf: certificate TBS and outer signature algorithms do not match")
	}
	if isWeakCertSigAlg(rawCert.SigAlg) {
		return fmt.Errorf("gopdf: insecure certificate signature algorithm %v", rawCert.SigAlg.Algorithm)
	}
	if !isISO32002Cert(issuer) && !isSHA3OrEd448SigAlg(rawCert.SigAlg) {
		if !selfPinned {
			err := child.CheckSignatureFrom(issuer)
			if err == nil {
				return nil
			}
			if !errors.Is(err, x509.ErrUnsupportedAlgorithm) {
				return err
			}
		} else {
			err := issuer.CheckSignature(child.SignatureAlgorithm, child.RawTBSCertificate, child.Signature)
			if err == nil {
				return nil
			}
			if !errors.Is(err, x509.ErrUnsupportedAlgorithm) {
				return err
			}
		}
	}
	return verifyOCSPSignatureWithSPKI(issuer.PublicKey, issuer.RawSubjectPublicKeyInfo,
		rawCert.SigAlg, rawCert.TBS.FullBytes, rawCert.Signature.Bytes)
}

func certAlreadyInPath(candidate *x509.Certificate, path []*x509.Certificate) bool {
	for _, p := range path {
		if bytes.Equal(p.Raw, candidate.Raw) {
			return true
		}
		if bytes.Equal(p.RawSubject, candidate.RawSubject) &&
			bytes.Equal(p.RawSubjectPublicKeyInfo, candidate.RawSubjectPublicKeyInfo) {
			return true
		}
	}
	return false
}

func matchDomainConstraint(name, constraint string) bool {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	constraint = strings.ToLower(strings.TrimSuffix(constraint, "."))
	if name == "" || constraint == "" {
		return false
	}
	if strings.HasPrefix(constraint, ".") {
		return strings.HasSuffix(name, constraint) && len(name) > len(constraint)
	}
	return name == constraint || strings.HasSuffix(name, "."+constraint)
}

func matchEmailConstraint(email, constraint string) bool {
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at == len(email)-1 {
		return false
	}
	local, host := email[:at], email[at+1:]
	if cat := strings.LastIndexByte(constraint, '@'); cat >= 0 {
		cLocal, cHost := constraint[:cat], constraint[cat+1:]
		return local == cLocal && strings.EqualFold(host, cHost)
	}
	return matchDomainConstraint(host, constraint)
}

func checkCertNameConstraints(ca, sub *x509.Certificate) error {
	if len(ca.ExcludedDNSDomains) > 0 || len(ca.PermittedDNSDomains) > 0 {
		for _, dns := range sub.DNSNames {
			for _, excl := range ca.ExcludedDNSDomains {
				if matchDomainConstraint(dns, excl) {
					return fmt.Errorf("gopdf: DNS name %q excluded by CA %q name constraints", dns, ca.Subject.CommonName)
				}
			}
			if len(ca.PermittedDNSDomains) > 0 {
				allowed := false
				for _, perm := range ca.PermittedDNSDomains {
					if matchDomainConstraint(dns, perm) {
						allowed = true
						break
					}
				}
				if !allowed {
					return fmt.Errorf("gopdf: DNS name %q not permitted by CA %q name constraints", dns, ca.Subject.CommonName)
				}
			}
		}
	}
	if len(ca.ExcludedEmailAddresses) > 0 || len(ca.PermittedEmailAddresses) > 0 {
		for _, email := range sub.EmailAddresses {
			for _, excl := range ca.ExcludedEmailAddresses {
				if matchEmailConstraint(email, excl) {
					return fmt.Errorf("gopdf: email %q excluded by CA %q name constraints", email, ca.Subject.CommonName)
				}
			}
			if len(ca.PermittedEmailAddresses) > 0 {
				allowed := false
				for _, perm := range ca.PermittedEmailAddresses {
					if matchEmailConstraint(email, perm) {
						allowed = true
						break
					}
				}
				if !allowed {
					return fmt.Errorf("gopdf: email %q not permitted by CA %q name constraints", email, ca.Subject.CommonName)
				}
			}
		}
	}
	if len(ca.ExcludedIPRanges) > 0 || len(ca.PermittedIPRanges) > 0 {
		for _, ip := range sub.IPAddresses {
			for _, excl := range ca.ExcludedIPRanges {
				if excl != nil && excl.Contains(ip) {
					return fmt.Errorf("gopdf: IP %s excluded by CA %q name constraints", ip.String(), ca.Subject.CommonName)
				}
			}
			if len(ca.PermittedIPRanges) > 0 {
				allowed := false
				for _, perm := range ca.PermittedIPRanges {
					if perm != nil && perm.Contains(ip) {
						allowed = true
						break
					}
				}
				if !allowed {
					return fmt.Errorf("gopdf: IP %s not permitted by CA %q name constraints", ip.String(), ca.Subject.CommonName)
				}
			}
		}
	}
	if len(ca.ExcludedURIDomains) > 0 || len(ca.PermittedURIDomains) > 0 {
		for _, u := range sub.URIs {
			if u == nil {
				continue
			}
			host := u.Hostname()
			for _, excl := range ca.ExcludedURIDomains {
				if matchDomainConstraint(host, excl) {
					return fmt.Errorf("gopdf: URI host %q excluded by CA %q name constraints", host, ca.Subject.CommonName)
				}
			}
			if len(ca.PermittedURIDomains) > 0 {
				allowed := false
				for _, perm := range ca.PermittedURIDomains {
					if matchDomainConstraint(host, perm) {
						allowed = true
						break
					}
				}
				if !allowed {
					return fmt.Errorf("gopdf: URI host %q not permitted by CA %q name constraints", host, ca.Subject.CommonName)
				}
			}
		}
	}
	return nil
}

func checkChainNameConstraints(chain []*x509.Certificate) error {
	for i := 1; i < len(chain); i++ {
		ca := chain[i]
		for j := 0; j < i; j++ {
			if err := checkCertNameConstraints(ca, chain[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkChainForKeyUsageCompat(chain []*x509.Certificate, required []x509.ExtKeyUsage) bool {
	if len(required) == 0 {
		return true
	}
	for _, r := range required {
		if r == x509.ExtKeyUsageAny {
			return true
		}
	}
	usages := append([]x509.ExtKeyUsage(nil), required...)
	remaining := len(usages)
NextCert:
	for i := len(chain) - 1; i >= 0; i-- {
		cert := chain[i]
		if len(cert.ExtKeyUsage) == 0 && len(cert.UnknownExtKeyUsage) == 0 {
			continue
		}
		for _, u := range cert.ExtKeyUsage {
			if u == x509.ExtKeyUsageAny {
				continue NextCert
			}
		}
	NextReq:
		for idx, req := range usages {
			if req == -1 {
				continue
			}
			for _, u := range cert.ExtKeyUsage {
				if u == req {
					continue NextReq
				}
			}
			usages[idx] = -1
			remaining--
			if remaining == 0 {
				return false
			}
		}
	}
	return true
}

func certNeedsCompat(c *x509.Certificate) bool {
	if c == nil {
		return false
	}
	if isISO32002Cert(c) {
		return true
	}
	if rawCert, _, err := parseRawCertAndTBSSigAlg(c.Raw); err == nil && isSHA3OrEd448SigAlg(rawCert.SigAlg) {
		return true
	}
	return false
}

// verifyCertChainCompat validates an X.509 certificate chain offline against
// roots and intermediates, supporting both standard and ISO/TS 32002 / SHA-3 CAs.
func verifyCertChainCompat(leaf *x509.Certificate, roots, intermediates []*x509.Certificate, at time.Time) ([][]*x509.Certificate, error) {
	return verifyCertChainCompatOpts(leaf, roots, intermediates, at, nil)
}

func verifyCertChainCompatOpts(leaf *x509.Certificate, roots, intermediates []*x509.Certificate, at time.Time, requiredEKU []x509.ExtKeyUsage) ([][]*x509.Certificate, error) {
	if leaf == nil {
		return nil, errors.New("gopdf: nil leaf certificate")
	}
	if at.IsZero() {
		at = time.Now()
	}
	dedupCerts := func(in []*x509.Certificate) []*x509.Certificate {
		seen := make(map[string]bool, len(in))
		out := make([]*x509.Certificate, 0, len(in))
		for _, c := range in {
			if c == nil || len(c.Raw) == 0 {
				continue
			}
			k := string(c.Raw)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, c)
		}
		return out
	}
	cleanRoots := dedupCerts(roots)
	if len(cleanRoots) == 0 {
		return nil, errors.New("gopdf: certificate chain verification requires at least one valid root certificate")
	}
	cleanInters := dedupCerts(intermediates)

	checkCertBasics := func(c *x509.Certificate) error {
		if len(c.UnhandledCriticalExtensions) > 0 {
			return x509.UnhandledCriticalExtension{}
		}
		if at.Before(c.NotBefore) || at.After(c.NotAfter) {
			return fmt.Errorf("gopdf: certificate %q is not valid at %s", c.Subject.CommonName, at.UTC().Format(time.RFC3339))
		}
		return nil
	}
	if err := checkCertBasics(leaf); err != nil {
		return nil, err
	}

	// Check if leaf itself is directly trusted as a pinned root.
	for _, r := range cleanRoots {
		if bytes.Equal(leaf.Raw, r.Raw) {
			if err := verifyCertSignatureCompat(leaf, r); err != nil {
				return nil, fmt.Errorf("gopdf: self-signed root signature invalid: %w", err)
			}
			ch := []*x509.Certificate{leaf}
			if !checkChainForKeyUsageCompat(ch, requiredEKU) {
				return nil, errors.New("gopdf: certificate extended key usage is not compatible")
			}
			return [][]*x509.Certificate{ch}, nil
		}
	}

	// Delegate to Go's crypto/x509 verifier whenever no ISO/TS 32002 keys or
	// SHA-3 / Ed448 signature algorithms are present in the candidate pool.
	needsCompat := certNeedsCompat(leaf)
	if !needsCompat {
		for _, c := range cleanRoots {
			if certNeedsCompat(c) {
				needsCompat = true
				break
			}
		}
	}
	if !needsCompat {
		for _, c := range cleanInters {
			if certNeedsCompat(c) {
				needsCompat = true
				break
			}
		}
	}
	if !needsCompat {
		rootPool := x509.NewCertPool()
		for _, r := range cleanRoots {
			rootPool.AddCert(r)
		}
		interPool := x509.NewCertPool()
		for _, im := range cleanInters {
			interPool.AddCert(im)
		}
		keyUsages := requiredEKU
		if len(keyUsages) == 0 {
			keyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageAny}
		}
		chains, err := leaf.Verify(x509.VerifyOptions{
			Roots:         rootPool,
			Intermediates: interPool,
			CurrentTime:   at,
			KeyUsages:     keyUsages,
		})
		if err != nil {
			return nil, fmt.Errorf("gopdf: certificate chain verification failed: %w", err)
		}
		return chains, nil
	}

	const (
		maxDepth     = 12
		maxSigChecks = 128
		maxChains    = 8
	)
	var (
		chains        [][]*x509.Certificate
		lastErr       error
		sigChecks     int
		budgetHit     bool
		failedAtDepth = make(map[string]int)
	)
	checkPathLen := func(ca *x509.Certificate, path []*x509.Certificate) error {
		if ca.BasicConstraintsValid && (ca.MaxPathLen > 0 || ca.MaxPathLenZero) {
			numIntermediates := len(path) - 1
			if numIntermediates > ca.MaxPathLen {
				return x509.CertificateInvalidError{Cert: ca, Reason: x509.TooManyIntermediates}
			}
		}
		return nil
	}

	var dfs func(cur *x509.Certificate, path []*x509.Certificate, depth int) bool
	dfs = func(cur *x509.Certificate, path []*x509.Certificate, depth int) bool {
		if depth > maxDepth || len(chains) >= maxChains || budgetHit {
			return false
		}
		curKey := string(cur.Raw)
		if minFail, ok := failedAtDepth[curKey]; ok && depth >= minFail {
			return false
		}
		foundHere := false

		// Try direct trust anchors first.
		for _, r := range cleanRoots {
			if len(chains) >= maxChains || budgetHit {
				break
			}
			if !bytes.Equal(cur.RawIssuer, r.RawSubject) {
				continue
			}
			if certAlreadyInPath(r, path) {
				continue
			}
			if err := checkCertBasics(r); err != nil {
				lastErr = err
				continue
			}
			if err := checkIssuerCAConstraints(r); err != nil {
				lastErr = err
				continue
			}
			if err := checkPathLen(r, path); err != nil {
				lastErr = err
				continue
			}
			sigChecks++
			if sigChecks > maxSigChecks {
				budgetHit = true
				lastErr = errors.New("gopdf: signature check limit reached while verifying certificate chain")
				break
			}
			if err := verifyCertSignatureCompat(cur, r); err != nil {
				lastErr = err
				continue
			}
			ch := append(append([]*x509.Certificate(nil), path...), r)
			if err := checkChainNameConstraints(ch); err != nil {
				lastErr = err
				continue
			}
			if !checkChainForKeyUsageCompat(ch, requiredEKU) {
				lastErr = errors.New("gopdf: certificate chain extended key usage is not compatible")
				continue
			}
			chains = append(chains, ch)
			foundHere = true
		}

		// Try intermediates.
		for _, im := range cleanInters {
			if len(chains) >= maxChains || budgetHit {
				break
			}
			if !bytes.Equal(cur.RawIssuer, im.RawSubject) {
				continue
			}
			if certAlreadyInPath(im, path) {
				continue
			}
			if err := checkCertBasics(im); err != nil {
				lastErr = err
				continue
			}
			if err := checkIssuerCAConstraints(im); err != nil {
				lastErr = err
				continue
			}
			if err := checkPathLen(im, path); err != nil {
				lastErr = err
				continue
			}
			sigChecks++
			if sigChecks > maxSigChecks {
				budgetHit = true
				lastErr = errors.New("gopdf: signature check limit reached while verifying certificate chain")
				break
			}
			if err := verifyCertSignatureCompat(cur, im); err != nil {
				lastErr = err
				continue
			}
			if dfs(im, append(path, im), depth+1) {
				foundHere = true
			}
		}

		if !foundHere && !budgetHit {
			if prev, ok := failedAtDepth[curKey]; !ok || depth < prev {
				failedAtDepth[curKey] = depth
			}
		}
		return foundHere
	}
	dfs(leaf, []*x509.Certificate{leaf}, 0)
	if len(chains) == 0 {
		if lastErr != nil {
			return nil, fmt.Errorf("gopdf: certificate chain verification failed: %w", lastErr)
		}
		return nil, errors.New("gopdf: certificate signed by unknown authority")
	}
	return chains, nil
}

// unused import guard
var _ = bytes.Equal
