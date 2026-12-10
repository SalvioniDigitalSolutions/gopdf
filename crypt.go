package gopdf

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rc4"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
)

// ErrPasswordRequired is returned when a file is encrypted and the
// supplied password (the empty string, for Open and NewReader) does not
// open it. Retry with OpenPassword or NewReaderPassword.
var ErrPasswordRequired = errors.New("gopdf: encrypted PDF requires a password")

// ErrPermsTampered is returned when an AES-256 (R=6) document's /Perms entry
// fails cryptographic verification against /P and /EncryptMetadata
// (ISO 32000-2 §7.6.4.3.3 Algorithm 2.A).
var ErrPermsTampered = errors.New("gopdf: /Encrypt /Perms verification failed")

// ErrGCMAuthFailed is returned when an ISO/TS 32003:2023 AES-256-GCM string or
// stream fails 128-bit GCM authentication tag verification (tampered or corrupt
// ciphertext).
var ErrGCMAuthFailed = errors.New("gopdf: AES-GCM authentication tag verification failed")

// Permissions is a set of operations an encrypted document allows. The
// PDF specification treats these as advisory: conforming viewers honor
// them, but they are not a security boundary — anyone able to open the
// document can extract its contents.
type Permissions uint32

// Permission bits, numbered as in the PDF specification's /P entry.
const (
	AllowPrint        Permissions = 1 << 2  // print at reduced resolution
	AllowModify       Permissions = 1 << 3  // change the document
	AllowCopy         Permissions = 1 << 4  // copy text and graphics
	AllowAnnotate     Permissions = 1 << 5  // add or modify annotations
	AllowFillForms    Permissions = 1 << 8  // fill in form fields
	AllowAccessible   Permissions = 1 << 9  // extract for accessibility
	AllowAssemble     Permissions = 1 << 10 // insert, rotate, delete pages
	AllowHighResPrint Permissions = 1 << 11 // print at full resolution

	// AllowAll grants every permission.
	AllowAll = AllowPrint | AllowModify | AllowCopy | AllowAnnotate |
		AllowFillForms | AllowAccessible | AllowAssemble | AllowHighResPrint
	// AllowNone grants nothing beyond opening the document.
	AllowNone Permissions = 0
)

// permissionBits converts a permission set to the /P integer, setting the
// reserved bits the specification requires.
func permissionBits(p Permissions) int32 {
	v := ^uint32(0)           // bits 13-32 and all others start set
	v &^= 0x3                 // bits 1-2 are reserved and must be 0
	v &^= uint32(AllowAll)    // clear every grantable bit...
	v |= uint32(p & AllowAll) // ...then set the granted ones
	return int32(v)
}

// cryptMethod is the algorithm a crypt filter applies.
type cryptMethod int

const (
	cryptNone cryptMethod = iota // /Identity: no encryption
	cryptRC4
	cryptAESV2  // AES-128-CBC
	cryptAESV3  // AES-256-CBC
	cryptAESGCM // ISO/TS 32003:2023 AES-256-GCM
)

// stdCrypt implements the PDF standard security handler.
type stdCrypt struct {
	key             []byte // file encryption key
	r               int    // revision
	stmF            cryptMethod
	strF            cryptMethod
	eff             cryptMethod          // /EFF embedded-file crypt filter (defaults to stmF)
	encryptMetadata bool                 // /EncryptMetadata (default true)
	permsVerified   bool                 // true when R>=5 /Perms decrypted and matched /P + /EncryptMetadata
	permsP          uint32               // authenticated permission bits decrypted from R>=5 /Perms
	hasPermsP       bool                 // true when permsP was decrypted from a well-formed /Perms
	permsMismatch   error                // non-nil when a well-formed /Perms disagrees with /P or /EncryptMetadata
	filters         map[Name]cryptMethod // named crypt filters from /CF (plus Identity)
	encDict         Dict                 // the /Encrypt dictionary (written verbatim, never encrypted)
	id              []byte
	kdfSalt         []byte       // ISO/TS 32004:2024 32-byte /KDFSalt
	macAlg          MACAlgorithm // active ISO/TS 32004 MAC algorithm
	recipPerms      uint32       // authenticated 4-byte permissions from public-key CMS payload[20:24]
	hasRecipPerms   bool         // true when recipPerms was decrypted from a 24-byte CMS payload
}

// padBytes is the standard 32-byte password padding string.
var padBytes = []byte{
	0x28, 0xBF, 0x4E, 0x5E, 0x4E, 0x75, 0x8A, 0x41, 0x64, 0x00, 0x4E, 0x56,
	0xFF, 0xFA, 0x01, 0x08, 0x2E, 0x2E, 0x00, 0xB6, 0xD0, 0x68, 0x3E, 0x80,
	0x2F, 0x0C, 0xA9, 0xFE, 0x64, 0x53, 0x69, 0x7A,
}

func padPassword(pw []byte) []byte {
	out := make([]byte, 32)
	n := copy(out, pw)
	copy(out[n:], padBytes)
	return out
}

// --- reading ---

// newStdCrypt builds a handler from a file's /Encrypt dictionary and
// authenticates the password (user first, then owner).
func (r *Reader) newStdCrypt(enc Dict, password string) (*stdCrypt, error) {
	switch filter, _ := r.resolve(enc["Filter"]).(Name); filter {
	case "Standard":
	case "Adobe.PubSec":
		return r.newPubKeyCrypt(enc)
	default:
		return nil, fmt.Errorf("gopdf: unsupported security handler /%s", filter)
	}
	v, _ := toInt(r.resolve(enc["V"]))
	rev, _ := toInt(r.resolve(enc["R"]))
	length, ok := toInt(r.resolve(enc["Length"]))
	if !ok || length <= 0 {
		length = 40
	}
	o, _ := r.resolve(enc["O"]).(String)
	u, _ := r.resolve(enc["U"]).(String)
	pVal, hasP := toInt(r.resolve(enc["P"]))
	encryptMetadata := true
	if b, ok := r.resolve(enc["EncryptMetadata"]).(bool); ok {
		encryptMetadata = b
	}

	c := &stdCrypt{
		r:               rev,
		encDict:         enc,
		encryptMetadata: encryptMetadata,
		filters:         map[Name]cryptMethod{"Identity": cryptNone},
	}
	if idArr, ok := r.resolve(r.trailer["ID"]).(Array); ok && len(idArr) > 0 {
		if s, ok := r.resolve(idArr[0]).(String); ok {
			c.id = []byte(s)
		}
	}

	// V4, V5, and V6 (ISO/TS 32003) select algorithms through named crypt filters.
	switch v {
	case 1:
		c.stmF, c.strF, c.eff = cryptRC4, cryptRC4, cryptRC4
		length = 40
	case 2:
		c.stmF, c.strF, c.eff = cryptRC4, cryptRC4, cryptRC4
	case 4, 5, 6:
		cf, _ := r.resolve(enc["CF"]).(Dict)
		parseCFEntry := func(f Dict) (cryptMethod, int, error) {
			bits := length
			if l, ok := toInt(r.resolve(f["Length"])); ok && l > 0 {
				// /Length here may be bytes or bits.
				if l <= 32 {
					bits = l * 8
				} else {
					bits = l
				}
			}
			if f["CFM"] == nil {
				return cryptNone, bits, nil
			}
			m, ok := r.resolve(f["CFM"]).(Name)
			if !ok {
				return cryptNone, 0, errors.New("gopdf: malformed crypt filter /CFM")
			}
			switch m {
			case "None":
				return cryptNone, bits, nil
			case "V2":
				return cryptRC4, bits, nil
			case "AESV2":
				return cryptAESV2, 128, nil
			case "AESV3":
				return cryptAESV3, 256, nil
			case "AESV4", "AESGCM":
				return cryptAESGCM, 256, nil
			default:
				return cryptNone, 0, fmt.Errorf("gopdf: unsupported crypt filter method /%s", m)
			}
		}
		for cfName, rawCF := range cf {
			if fd, ok := r.resolve(rawCF).(Dict); ok {
				m, _, err := parseCFEntry(fd)
				if err != nil {
					return nil, err
				}
				c.filters[cfName] = m
			}
		}
		// A filter name that /CF does not define is an error rather than
		// silently no encryption: reading it as Identity would hand back
		// ciphertext as content (and write plaintext on an update).
		lookup := func(key Name) (cryptMethod, int, error) {
			name, _ := r.resolve(enc[key]).(Name)
			if name == "" || name == "Identity" {
				return cryptNone, length, nil
			}
			f, ok := r.resolve(cf[name]).(Dict)
			if !ok {
				return cryptNone, 0, fmt.Errorf("gopdf: unknown crypt filter /%s", name)
			}
			return parseCFEntry(f)
		}
		var stmLen, strLen int
		var err error
		if c.stmF, stmLen, err = lookup("StmF"); err != nil {
			return nil, err
		}
		if c.strF, strLen, err = lookup("StrF"); err != nil {
			return nil, err
		}
		length = maxInt(stmLen, strLen)
		if _, hasEFF := enc["EFF"]; hasEFF {
			effMethod, effBits, err := lookup("EFF")
			if err != nil {
				return nil, err
			}
			c.eff = effMethod
			if c.stmF == cryptNone && c.strF == cryptNone && effBits > 0 {
				length = effBits
			}
		} else {
			c.eff = c.stmF
		}
	default:
		return nil, fmt.Errorf("gopdf: unsupported encryption version V=%d", v)
	}

	if v >= 5 && rev < 5 {
		return nil, fmt.Errorf("gopdf: invalid revision R=%d for V=%d", rev, v)
	}

	pw := []byte(password)
	if rev >= 5 {
		key, err := authenticateV5(pw, []byte(o), []byte(u),
			bytesOf(r.resolve(enc["OE"])), bytesOf(r.resolve(enc["UE"])), rev)
		if err != nil {
			return nil, err
		}
		c.key = key
		permsStr, ok := r.resolve(enc["Perms"]).(String)
		if !hasP || !ok || len(permsStr) != 16 {
			return nil, ErrPermsTampered
		}
		gotP, gotMeta, err := decodeV5Perms(key, []byte(permsStr))
		if err != nil {
			return nil, err
		}
		c.permsP, c.hasPermsP = uint32(gotP), true
		// A well-formed /Perms that disagrees with /P or /EncryptMetadata
		// does not stop the file from opening (other readers only warn);
		// PermissionsVerified reports false, PermissionsMismatch says why, and
		// MACRequired also honours the authenticated bits so editing /P
		// cannot switch off a required MAC.
		if gotP != int32(pVal) || gotMeta != encryptMetadata {
			c.permsMismatch = fmt.Errorf("%w: /Perms holds P=%d EncryptMetadata=%t, the dictionary has P=%d EncryptMetadata=%t",
				ErrPermsTampered, gotP, gotMeta, int32(pVal), encryptMetadata)
		} else {
			c.permsVerified = true
		}
		return c, nil
	}

	n := length / 8
	if n < 5 {
		n = 5
	}
	if n > 16 {
		n = 16
	}
	if len(o) < 32 || len(u) < 16 {
		return nil, errors.New("gopdf: malformed /Encrypt dictionary")
	}

	// Revisions 2-4 take the password in PDFDocEncoding (ISO 32000-1
	// §7.6.3.3), which is how Acrobat and qpdf store a non-ASCII one; the
	// UTF-8 bytes are tried as well, for producers that used them.
	cands := [][]byte{pw}
	if doc, ok := legacyPasswordBytes(password); ok && !bytes.Equal(doc, pw) {
		cands = append(cands, doc)
	}
	for _, pw := range cands {
		// Try the password as the user password, then as the owner password
		// (which recovers the user password first).
		key := legacyFileKey(pw, []byte(o), int32(pVal), c.id, rev, n, encryptMetadata)
		if legacyAuthUser(key, []byte(u), c.id, rev) {
			c.key = key
			return c, nil
		}
		if userPw, ok := legacyRecoverUserPassword(pw, []byte(o), rev, n); ok {
			key = legacyFileKey(userPw, []byte(o), int32(pVal), c.id, rev, n, encryptMetadata)
			if legacyAuthUser(key, []byte(u), c.id, rev) {
				c.key = key
				return c, nil
			}
		}
	}
	return nil, ErrPasswordRequired
}

// legacyPasswordBytes encodes a password in PDFDocEncoding, as revisions
// 2-4 of the standard security handler require, reporting false when a
// character has no PDFDocEncoding code.
func legacyPasswordBytes(s string) ([]byte, bool) {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		found := false
		for b := 0; b < 256; b++ {
			code := pdfDocEncoding[b]
			if code == 0 {
				code = rune(b)
			}
			if code == r {
				out = append(out, byte(b))
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return out, true
}

// legacyPasswordOrUTF8 is the byte form a revision 2-4 password is
// written with: PDFDocEncoding where it can be, the UTF-8 otherwise.
func legacyPasswordOrUTF8(s string) []byte {
	if b, ok := legacyPasswordBytes(s); ok {
		return b
	}
	return []byte(s)
}

func bytesOf(v any) []byte {
	s, _ := v.(String)
	return []byte(s)
}

// legacyFileKey implements Algorithm 2: the RC4/AES-128 file key.
func legacyFileKey(pw, o []byte, p int32, id []byte, rev, n int, encryptMetadata bool) []byte {
	h := md5.New()
	h.Write(padPassword(pw))
	h.Write(o[:32])
	var pb [4]byte
	binary.LittleEndian.PutUint32(pb[:], uint32(p))
	h.Write(pb[:])
	h.Write(id)
	if rev >= 4 && !encryptMetadata {
		h.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF})
	}
	key := h.Sum(nil)
	if rev >= 3 {
		for i := 0; i < 50; i++ {
			sum := md5.Sum(key[:n])
			key = sum[:]
		}
	}
	return key[:n]
}

// legacyAuthUser implements Algorithms 4 and 6: verify the /U entry.
func legacyAuthUser(key, u, id []byte, rev int) bool {
	if rev == 2 {
		want, err := rc4Apply(key, padBytes)
		return err == nil && len(u) >= 32 && bytes.Equal(want, u[:32])
	}
	h := md5.New()
	h.Write(padBytes)
	h.Write(id)
	data := h.Sum(nil)
	data, err := rc4Apply(key, data)
	if err != nil {
		return false
	}
	tmp := make([]byte, len(key))
	for i := 1; i <= 19; i++ {
		for j := range key {
			tmp[j] = key[j] ^ byte(i)
		}
		if data, err = rc4Apply(tmp, data); err != nil {
			return false
		}
	}
	return len(u) >= 16 && bytes.Equal(data[:16], u[:16])
}

// legacyRecoverUserPassword implements Algorithm 7: derive the user
// password from the owner password and the /O entry.
func legacyRecoverUserPassword(ownerPw, o []byte, rev, n int) ([]byte, bool) {
	sum := md5.Sum(padPassword(ownerPw))
	key := sum[:]
	if rev >= 3 {
		for i := 0; i < 50; i++ {
			s := md5.Sum(key)
			key = s[:]
		}
	}
	key = key[:n]
	data := append([]byte(nil), o[:32]...)
	if rev == 2 {
		out, err := rc4Apply(key, data)
		return out, err == nil
	}
	tmp := make([]byte, len(key))
	for i := 19; i >= 0; i-- {
		for j := range key {
			tmp[j] = key[j] ^ byte(i)
		}
		out, err := rc4Apply(tmp, data)
		if err != nil {
			return nil, false
		}
		data = out
	}
	return data, true
}

// authenticateV5 implements the AES-256 handler (revisions 5 and 6).
// For R=6 (ISO 32000-2 §7.6.3.3.2), the password is first normalized with
// RFC 4013 SASLprep (NFKC), falling back to raw UTF-8 for producers that did
// not apply SASLprep.
func authenticateV5(pw, o, u, oe, ue []byte, rev int) ([]byte, error) {
	if len(u) < 48 {
		return nil, errors.New("gopdf: malformed /U entry")
	}
	tryPw := func(cand []byte) ([]byte, bool, error) {
		if len(cand) > 127 {
			cand = cand[:127]
		}
		uValidation, uKeySalt := u[32:40], u[40:48]
		if bytes.Equal(hash2B(cand, uValidation, nil, rev), u[:32]) {
			ikey := hash2B(cand, uKeySalt, nil, rev)
			k, err := aesNoPadDecrypt(ikey, make([]byte, 16), ue)
			if err != nil {
				return nil, true, err
			}
			if len(k) != 32 {
				return nil, true, errors.New("gopdf: malformed /UE entry")
			}
			return k, true, nil
		}
		if len(o) >= 48 && len(oe) > 0 {
			oValidation, oKeySalt := o[32:40], o[40:48]
			if bytes.Equal(hash2B(cand, oValidation, u[:48], rev), o[:32]) {
				ikey := hash2B(cand, oKeySalt, u[:48], rev)
				k, err := aesNoPadDecrypt(ikey, make([]byte, 16), oe)
				if err != nil {
					return nil, true, err
				}
				if len(k) != 32 {
					return nil, true, errors.New("gopdf: malformed /OE entry")
				}
				return k, true, nil
			}
		}
		return nil, false, nil
	}
	if rev >= 6 {
		if prep, err := saslprepPassword(string(pw)); err == nil {
			if k, matched, err := tryPw(prep); matched {
				return k, err
			}
			rawTrunc := pw
			if len(rawTrunc) > 127 {
				rawTrunc = rawTrunc[:127]
			}
			if bytes.Equal(prep, rawTrunc) {
				return nil, ErrPasswordRequired
			}
		}
	}
	if k, matched, err := tryPw(pw); matched {
		return k, err
	}
	return nil, ErrPasswordRequired
}

// hash2B is the password hash for revision 6 (Algorithm 2.B); revision 5
// uses a single SHA-256.
func hash2B(pw, salt, udata []byte, rev int) []byte {
	h := sha256.New()
	h.Write(pw)
	h.Write(salt)
	h.Write(udata)
	k := h.Sum(nil)
	if rev < 6 {
		return k
	}
	var e []byte
	for round := 0; ; round++ {
		var k1 []byte
		for i := 0; i < 64; i++ {
			k1 = append(k1, pw...)
			k1 = append(k1, k...)
			k1 = append(k1, udata...)
		}
		block, err := aes.NewCipher(k[:16])
		if err != nil {
			return k
		}
		e = make([]byte, len(k1)-len(k1)%16)
		cipher.NewCBCEncrypter(block, k[16:32]).CryptBlocks(e, k1[:len(e)])
		sum := 0
		for _, b := range e[:16] {
			sum += int(b)
		}
		var hh hash.Hash
		switch sum % 3 {
		case 0:
			hh = sha256.New()
		case 1:
			hh = sha512.New384()
		default:
			hh = sha512.New()
		}
		hh.Write(e)
		k = hh.Sum(nil)
		if round >= 63 && int(e[len(e)-1]) <= round-31 {
			break
		}
	}
	return k[:32]
}

// --- per-object keys and transforms ---

// objectKey derives the key for one object; AES-256 uses the file key
// directly.
func (c *stdCrypt) objectKey(num, gen int, method cryptMethod) []byte {
	if method == cryptAESV3 || method == cryptAESGCM || c.r >= 5 {
		return c.key
	}
	h := md5.New()
	h.Write(c.key)
	h.Write([]byte{byte(num), byte(num >> 8), byte(num >> 16), byte(gen), byte(gen >> 8)})
	if method == cryptAESV2 {
		h.Write([]byte{0x73, 0x41, 0x6C, 0x54}) // "sAlT"
	}
	key := h.Sum(nil)
	n := len(c.key) + 5
	if n > 16 {
		n = 16
	}
	return key[:n]
}

func (c *stdCrypt) decrypt(num, gen int, data []byte, method cryptMethod) ([]byte, error) {
	switch method {
	case cryptNone:
		return data, nil
	case cryptRC4:
		return rc4Apply(c.objectKey(num, gen, method), data)
	case cryptAESGCM:
		return aesGCMDecrypt(c.objectKey(num, gen, method), data)
	default:
		return aesCBCDecrypt(c.objectKey(num, gen, method), data)
	}
}

func (c *stdCrypt) encrypt(num, gen int, data []byte, method cryptMethod) ([]byte, error) {
	switch method {
	case cryptNone:
		return data, nil
	case cryptRC4:
		return rc4Apply(c.objectKey(num, gen, method), data)
	case cryptAESGCM:
		return aesGCMEncrypt(c.objectKey(num, gen, method), data)
	default:
		return aesCBCEncrypt(c.objectKey(num, gen, method), data)
	}
}

// aesGCMEncrypt encrypts data with ISO/TS 32003:2023 AES-256-GCM:
// 12-byte random nonce || ciphertext || 16-byte authentication tag, empty AAD.
func aesGCMEncrypt(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, data, nil), nil
}

// aesGCMDecrypt decrypts and authenticates an ISO/TS 32003:2023 AES-256-GCM
// payload (12-byte nonce || ciphertext || 16-byte tag, empty AAD).
func aesGCMDecrypt(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(data) < ns+gcm.Overhead() {
		return nil, ErrGCMAuthFailed
	}
	plain, err := gcm.Open(nil, data[:ns], data[ns:], nil)
	if err != nil {
		return nil, ErrGCMAuthFailed
	}
	return plain, nil
}

func rc4Apply(key, data []byte) ([]byte, error) {
	ci, err := rc4.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	ci.XORKeyStream(out, data)
	return out, nil
}

// aesCBCDecrypt decrypts data whose first 16 bytes are the IV, removing
// PKCS#7 padding.
func aesCBCDecrypt(key, data []byte) ([]byte, error) {
	if len(data) < aes.BlockSize {
		return nil, nil // empty or truncated payload decrypts to nothing
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	iv, body := data[:aes.BlockSize], data[aes.BlockSize:]
	body = body[:len(body)-len(body)%aes.BlockSize]
	if len(body) == 0 {
		return nil, nil
	}
	out := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, body)
	if pad := int(out[len(out)-1]); pad >= 1 && pad <= aes.BlockSize && pad <= len(out) {
		valid := true
		for i := len(out) - pad; i < len(out); i++ {
			if out[i] != byte(pad) {
				valid = false
				break
			}
		}
		if valid {
			out = out[:len(out)-pad]
		}
	}
	return out, nil
}

func aesCBCEncrypt(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	pad := aes.BlockSize - len(data)%aes.BlockSize
	padded := append(append([]byte(nil), data...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, aes.BlockSize+len(padded))
	if _, err := rand.Read(out[:aes.BlockSize]); err != nil {
		return nil, err
	}
	cipher.NewCBCEncrypter(block, out[:aes.BlockSize]).CryptBlocks(out[aes.BlockSize:], padded)
	return out, nil
}

// aesNoPadDecrypt decrypts with an explicit IV and no padding, as used for
// the /UE and /OE key-unwrapping entries.
func aesNoPadDecrypt(key, iv, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("gopdf: malformed key-unwrapping entry")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	return out, nil
}

func aesNoPadEncrypt(key, iv, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, data)
	return out, nil
}

// --- writing ---

// EncryptionMethod selects the algorithm used to protect a document.
type EncryptionMethod int

const (
	// AES128 is AES-128 with revision 4, readable by essentially every
	// PDF viewer in use.
	AES128 EncryptionMethod = iota
	// AES256 is AES-256 with revision 6 (PDF 2.0), the strongest option;
	// it requires a reasonably modern viewer.
	AES256
	// AES256GCM is ISO/TS 32003:2023 authenticated AES-256-GCM encryption
	// for PDF 2.0 (/CFM /AESV4, V=6, R=7, 12-byte nonce + 16-byte GCM tag).
	AES256GCM
)

// Encrypt turns on encryption for the document. The user password is
// required to open the file (an empty user password means anyone can open
// it, but the permissions still apply); the owner password grants full
// access. Passing an empty owner password reuses the user password.
//
// Encrypted output is not byte-deterministic: each save uses fresh random
// salts and initialization vectors.
//
// Permissions are advisory — conforming viewers honor them, but they do
// not protect against a determined reader who can open the document.
func (d *Document) Encrypt(userPassword, ownerPassword string, perms Permissions, method EncryptionMethod) {
	d.encryptSetup = &encryptSetup{
		user:   userPassword,
		owner:  ownerPassword,
		perms:  perms,
		method: method,
	}
}

// EncryptEmbeddedFilesOnly encrypts only embedded file streams (/EFF, ISO
// 32000-1 §7.6.5 Table 20) while leaving page content and document strings
// unencrypted (/StmF /Identity, /StrF /Identity).
func (d *Document) EncryptEmbeddedFilesOnly(userPassword, ownerPassword string, perms Permissions, method EncryptionMethod) {
	d.encryptSetup = &encryptSetup{
		user:      userPassword,
		owner:     ownerPassword,
		perms:     perms,
		method:    method,
		effOnly:   true,
		plainMeta: true,
	}
}

// verifyV5Perms validates the 16-byte AES-256 ECB-encrypted /Perms entry per
// ISO 32000-2 §7.6.4.3.3 Algorithm 2.A step (d).
func verifyV5Perms(fileKey, perms []byte, wantP int32, wantEncryptMeta bool) error {
	gotP, gotMeta, err := decodeV5Perms(fileKey, perms)
	if err != nil {
		return err
	}
	if gotP != wantP || gotMeta != wantEncryptMeta {
		return ErrPermsTampered
	}
	return nil
}

// decodeV5Perms decrypts the 16-byte /Perms entry and returns the permission
// bits and EncryptMetadata flag it authenticates. It fails with
// ErrPermsTampered when the block is not a well-formed /Perms value (wrong
// size, or the 0xFFFFFFFF filler, T/F flag or "adb" marker is missing).
func decodeV5Perms(fileKey, perms []byte) (int32, bool, error) {
	if len(fileKey) != 32 || len(perms) != 16 {
		return 0, false, ErrPermsTampered
	}
	block, err := aes.NewCipher(fileKey)
	if err != nil {
		return 0, false, err
	}
	var dec [16]byte
	block.Decrypt(dec[:], perms[:16])
	if dec[4] != 0xFF || dec[5] != 0xFF || dec[6] != 0xFF || dec[7] != 0xFF {
		return 0, false, ErrPermsTampered
	}
	if dec[9] != 'a' || dec[10] != 'd' || dec[11] != 'b' {
		return 0, false, ErrPermsTampered
	}
	if dec[8] != 'T' && dec[8] != 'F' {
		return 0, false, ErrPermsTampered
	}
	return int32(binary.LittleEndian.Uint32(dec[0:4])), dec[8] == 'T', nil
}

// PermissionsVerified reports whether an AES-256 (R=5/6) encrypted document's
// /Perms entry was cryptographically verified against /P and /EncryptMetadata.
// It is false for a file that opened although its /Perms disagrees with /P;
// PermissionsMismatch then describes the disagreement.
func (r *Reader) PermissionsVerified() bool {
	return r.crypt != nil && r.crypt.permsVerified
}

// PermissionsMismatch returns a non-nil error, wrapping ErrPermsTampered, when
// an AES-256 (R=5/6) document's /Perms entry is well formed but disagrees
// with /P or /EncryptMetadata. Such a file still opens, as it does in other
// readers, but its /P may have been edited after encryption: trust the
// permissions only when PermissionsVerified reports true. A missing or
// malformed /Perms still refuses to open with ErrPermsTampered.
func (r *Reader) PermissionsMismatch() error {
	if r.crypt == nil {
		return nil
	}
	return r.crypt.permsMismatch
}

// encryptSetup holds the requested encryption parameters until save time,
// when the document ID is known.
type encryptSetup struct {
	user, owner string
	perms       Permissions
	method      EncryptionMethod
	pubKey      bool
	pubKeyOAEP  bool
	recipients  []Recipient
	effOnly     bool
	plainMeta   bool
	macAlg      MACAlgorithm
}

// build produces the handler and the /Encrypt dictionary for a document
// with the given first ID element.
func (e *encryptSetup) build(id []byte) (*stdCrypt, error) {
	if e.pubKey || len(e.recipients) > 0 {
		macEnabled := e.macAlg != MACNone && (e.method == AES256 || e.method == AES256GCM)
		c, err := buildPubKeyCryptEx(e.recipients, e.method, e.pubKeyOAEP, e.effOnly, macEnabled)
		if err != nil {
			return nil, err
		}
		if e.macAlg != MACNone && c.r >= 6 {
			salt := make([]byte, 32)
			if _, err := rand.Read(salt); err != nil {
				return nil, err
			}
			c.kdfSalt = salt
			c.macAlg = e.macAlg
			c.encDict["KDFSalt"] = String(salt)
		}
		return c, nil
	}
	owner := e.owner
	if owner == "" {
		owner = e.user
	}
	p := permissionBits(e.perms)
	if e.macAlg != MACNone && (e.method == AES256 || e.method == AES256GCM) {
		// ISO/TS 32004:2024 Table 22: permission bit 13 = 0 mandates MAC protection.
		p &^= 1 << 12
	}
	encryptMeta := !e.plainMeta
	var c *stdCrypt
	var err error
	if e.method == AES256 || e.method == AES256GCM {
		c, err = buildAES256(e.user, owner, p, encryptMeta, e.method == AES256GCM)
	} else {
		c, err = buildAES128(e.user, owner, p, id, encryptMeta)
	}
	if err != nil {
		return nil, err
	}
	if e.macAlg != MACNone && c.r >= 6 {
		salt := make([]byte, 32)
		if _, err := rand.Read(salt); err != nil {
			return nil, err
		}
		c.kdfSalt = salt
		c.macAlg = e.macAlg
		c.encDict["KDFSalt"] = String(salt)
	}
	c.eff = c.stmF
	c.encryptMetadata = encryptMeta
	c.filters = map[Name]cryptMethod{"Identity": cryptNone, "StdCF": c.stmF}
	if e.effOnly {
		c.eff = c.stmF
		c.stmF = cryptNone
		c.strF = cryptNone
		c.encDict["StmF"] = Name("Identity")
		c.encDict["StrF"] = Name("Identity")
		c.encDict["EFF"] = Name("StdCF")
		if cf, ok := c.encDict["CF"].(Dict); ok {
			if std, ok := cf["StdCF"].(Dict); ok {
				std["AuthEvent"] = Name("EFOpen")
			}
		}
	}
	return c, nil
}

// AuthEvent returns the /AuthEvent name ("DocOpen" or "EFOpen") of the
// document's active crypt filter (ISO 32000-1 §7.6.5 Table 25), or "" if
// unencrypted.
func (r *Reader) AuthEvent() string {
	enc, ok := r.resolve(r.trailer["Encrypt"]).(Dict)
	if !ok {
		return ""
	}
	cf, ok := r.resolve(enc["CF"]).(Dict)
	if !ok {
		return "DocOpen"
	}
	for _, key := range []Name{"EFF", "StmF", "StrF"} {
		if fn, ok := r.resolve(enc[key]).(Name); ok && fn != "" && fn != "Identity" {
			if fd, ok := r.resolve(cf[fn]).(Dict); ok {
				if ae, ok := r.resolve(fd["AuthEvent"]).(Name); ok && ae != "" {
					return string(ae)
				}
			}
		}
	}
	return "DocOpen"
}

func buildAES128(userPw, ownerPw string, p int32, id []byte, encryptMetadata bool) (*stdCrypt, error) {
	const n = 16 // 128-bit key
	// Algorithm 3: the /O entry.
	sum := md5.Sum(padPassword(legacyPasswordOrUTF8(ownerPw)))
	okey := sum[:]
	for i := 0; i < 50; i++ {
		s := md5.Sum(okey)
		okey = s[:]
	}
	okey = okey[:n]
	o, err := rc4Apply(okey, padPassword(legacyPasswordOrUTF8(userPw)))
	if err != nil {
		return nil, err
	}
	tmp := make([]byte, n)
	for i := 1; i <= 19; i++ {
		for j := 0; j < n; j++ {
			tmp[j] = okey[j] ^ byte(i)
		}
		if o, err = rc4Apply(tmp, o); err != nil {
			return nil, err
		}
	}

	key := legacyFileKey(legacyPasswordOrUTF8(userPw), o, p, id, 4, n, encryptMetadata)

	// Algorithm 5: the /U entry.
	h := md5.New()
	h.Write(padBytes)
	h.Write(id)
	u, err := rc4Apply(key, h.Sum(nil))
	if err != nil {
		return nil, err
	}
	for i := 1; i <= 19; i++ {
		for j := 0; j < n; j++ {
			tmp[j] = key[j] ^ byte(i)
		}
		if u, err = rc4Apply(tmp, u); err != nil {
			return nil, err
		}
	}
	u = append(u, make([]byte, 16)...) // pad to the required 32 bytes

	return &stdCrypt{
		key: key, r: 4, stmF: cryptAESV2, strF: cryptAESV2, encryptMetadata: encryptMetadata, id: id,
		encDict: Dict{
			"Filter": Name("Standard"), "V": int64(4), "R": int64(4),
			"Length": int64(128), "P": int64(p),
			"O": String(o), "U": String(u),
			"EncryptMetadata": encryptMetadata,
			"StmF":            Name("StdCF"), "StrF": Name("StdCF"),
			"CF": Dict{"StdCF": Dict{
				"CFM": Name("AESV2"), "AuthEvent": Name("DocOpen"),
				"Length": int64(16),
			}},
		},
	}, nil
}

func buildAES256(userPw, ownerPw string, p int32, encryptMetadata, useGCM bool) (*stdCrypt, error) {
	key := make([]byte, 32)
	salts := make([]byte, 32) // user validation+key, owner validation+key
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if _, err := rand.Read(salts); err != nil {
		return nil, err
	}
	uVal, uKey := salts[0:8], salts[8:16]
	oVal, oKey := salts[16:24], salts[24:32]

	uPw := saslprepBytes(userPw)
	oPw := saslprepBytes(ownerPw)
	u := append(append(hash2B(uPw, uVal, nil, 6), uVal...), uKey...)
	ue, err := aesNoPadEncrypt(hash2B(uPw, uKey, nil, 6), make([]byte, 16), key)
	if err != nil {
		return nil, err
	}
	o := append(append(hash2B(oPw, oVal, u, 6), oVal...), oKey...)
	oe, err := aesNoPadEncrypt(hash2B(oPw, oKey, u, 6), make([]byte, 16), key)
	if err != nil {
		return nil, err
	}

	// The /Perms entry is the permission bits encrypted with the file key
	// in ECB mode, letting a viewer detect tampering with /P.
	permsBlock := make([]byte, 16)
	binary.LittleEndian.PutUint32(permsBlock[0:], uint32(p))
	metaFlag := byte('T')
	if !encryptMetadata {
		metaFlag = 'F'
	}
	copy(permsBlock[4:], []byte{0xFF, 0xFF, 0xFF, 0xFF, metaFlag, 'a', 'd', 'b'})
	if _, err := rand.Read(permsBlock[12:]); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	perms := make([]byte, 16)
	block.Encrypt(perms, permsBlock)

	cm := cryptAESV3
	cfm := Name("AESV3")
	v, r := int64(5), int64(6)
	if useGCM {
		cm = cryptAESGCM
		cfm = Name("AESV4")
		v, r = 6, 7
	}
	return &stdCrypt{
		key: key, r: int(r), stmF: cm, strF: cm, encryptMetadata: encryptMetadata,
		encDict: Dict{
			"Filter": Name("Standard"), "V": v, "R": r,
			"Length": int64(256), "P": int64(p),
			"O": String(o), "U": String(u),
			"OE": String(oe), "UE": String(ue), "Perms": String(perms),
			"EncryptMetadata": encryptMetadata,
			"StmF":            Name("StdCF"), "StrF": Name("StdCF"),
			"CF": Dict{"StdCF": Dict{
				"CFM": cfm, "AuthEvent": Name("DocOpen"),
				"Length": int64(32),
			}},
		},
	}, nil
}
