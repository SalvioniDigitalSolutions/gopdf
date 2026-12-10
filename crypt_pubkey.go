package gopdf

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"os"
	"reflect"
)

// Public-key security handlers (ISO 32000-1 §7.6.4, /Filter /Adobe.PubSec).
//
// Each recipient receives a CMS EnvelopedData (RFC 5652 §6) encrypting a
// 24-byte payload: a 20-byte random seed shared across all recipients
// followed by the recipient's 4-byte big-endian permission flags. The PDF
// file encryption key is derived by hashing the seed followed by every
// recipient's DER-encoded EnvelopedData (SHA-1 for AES-128 / V=4, SHA-256
// for AES-256 / V=5).

// ErrCertificateRequired is returned when a PDF uses public-key encryption
// and no matching certificate/key was supplied.
var ErrCertificateRequired = errors.New("gopdf: public-key encrypted PDF requires a matching certificate and private key")

// Recipient names one recipient of a public-key encrypted PDF together
// with the permissions granted to them.
type Recipient struct {
	Certificate *x509.Certificate
	Permissions Permissions
}

// EncryptPublicKey protects the document with public-key encryption
// (/Filter /Adobe.PubSec, /SubFilter /adbe.pkcs7.s5). Any recipient in
// recipients can open the document with their certificate and private key.
// RSA recipient certificates are supported.
func (d *Document) EncryptPublicKey(recipients []Recipient, method EncryptionMethod) {
	cp := append([]Recipient(nil), recipients...)
	d.encryptSetup = &encryptSetup{
		pubKey:     true,
		recipients: cp,
		method:     method,
	}
}

// EncryptPublicKeyOAEP protects the document with public-key encryption using
// RSAES-OAEP (SHA-256) key wrapping instead of RSA PKCS#1 v1.5.
func (d *Document) EncryptPublicKeyOAEP(recipients []Recipient, method EncryptionMethod) {
	cp := append([]Recipient(nil), recipients...)
	d.encryptSetup = &encryptSetup{
		pubKey:     true,
		pubKeyOAEP: true,
		recipients: cp,
		method:     method,
	}
}

// EncryptPublicKeyEmbeddedFilesOnly protects only embedded file streams (/EFF
// with /AuthEvent /EFOpen) using public-key encryption, leaving page content
// and strings unencrypted.
func (d *Document) EncryptPublicKeyEmbeddedFilesOnly(recipients []Recipient, method EncryptionMethod) {
	cp := append([]Recipient(nil), recipients...)
	d.encryptSetup = &encryptSetup{
		pubKey:     true,
		recipients: cp,
		method:     method,
		effOnly:    true,
		plainMeta:  true,
	}
}

// OpenPublicKey opens a public-key encrypted PDF from disk using the
// recipient's certificate (may be nil to try all recipients) and RSA private
// key. For elliptic-curve (ECDH) keys, use OpenPublicKeyWithKey.
func OpenPublicKey(path string, cert *x509.Certificate, key crypto.Decrypter) (*Reader, error) {
	return OpenPublicKeyWithKey(path, cert, key)
}

// OpenPublicKeyWithKey opens a public-key encrypted PDF from disk using any
// supported recipient private key (RSA crypto.Decrypter, *ecdsa.PrivateKey, or
// *ecdh.PrivateKey for ISO 32000-2 §7.6.5 ECDH KeyAgreeRecipientInfo).
func OpenPublicKeyWithKey(path string, cert *x509.Certificate, key crypto.PrivateKey) (*Reader, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := NewReaderPublicKeyWithKey(data, cert, key)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, path)
	}
	return r, nil
}

// NewReaderPublicKey parses a public-key encrypted PDF held in memory using an
// RSA crypto.Decrypter key. For ECDH keys, use NewReaderPublicKeyWithKey.
func NewReaderPublicKey(data []byte, cert *x509.Certificate, key crypto.Decrypter) (*Reader, error) {
	return NewReaderPublicKeyWithKey(data, cert, key)
}

// NewReaderPublicKeyWithKey parses a public-key encrypted PDF held in memory
// using an RSA (crypto.Decrypter) or elliptic-curve (*ecdsa.PrivateKey /
// *ecdh.PrivateKey) recipient private key.
func NewReaderPublicKeyWithKey(data []byte, cert *x509.Certificate, key crypto.PrivateKey) (*Reader, error) {
	if !bytes.Contains(head(data, 1024), []byte("%PDF-")) {
		return nil, errors.New("gopdf: not a PDF file")
	}
	r := &Reader{
		data:      data,
		xref:      make(map[int]xrefEntry),
		trailer:   make(Dict),
		cache:     make(map[int]any),
		loading:   make(map[int]bool),
		objStms:   make(map[int]*objStm),
		pubCert:   cert,
		pubKeyDec: key,
	}
	if err := r.load(""); err != nil {
		return nil, err
	}
	return r, nil
}

// --- CMS EnvelopedData ASN.1 structures (RFC 5652 §6, RFC 5753) ---

var (
	oidEnvelopedData         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 3}
	oidRSAESOAEP             = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 7}
	oidPSpecified            = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 9}
	oidSHA224                = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 4}
	oidAES128CBC             = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 2}
	oidAES192CBC             = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 22}
	oidAES256CBC             = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}
	oidAES128Wrap            = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 5}
	oidAES256Wrap            = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 45}
	oidDESEDE3CBC            = asn1.ObjectIdentifier{1, 2, 840, 113549, 3, 7}
	oidECPublicKey           = asn1.ObjectIdentifier{1, 2, 840, 10045, 2, 1}
	oidNamedCurveP256        = asn1.ObjectIdentifier{1, 2, 840, 10045, 3, 1, 7}
	oidNamedCurveP384        = asn1.ObjectIdentifier{1, 3, 132, 0, 34}
	oidNamedCurveP521        = asn1.ObjectIdentifier{1, 3, 132, 0, 35}
	oidECDHStdSHA224KDF      = asn1.ObjectIdentifier{1, 3, 132, 1, 11, 0}
	oidECDHStdSHA256KDF      = asn1.ObjectIdentifier{1, 3, 132, 1, 11, 1}
	oidECDHStdSHA384KDF      = asn1.ObjectIdentifier{1, 3, 132, 1, 11, 2}
	oidECDHStdSHA512KDF      = asn1.ObjectIdentifier{1, 3, 132, 1, 11, 3}
	oidECDHStdSHA1KDF        = asn1.ObjectIdentifier{1, 3, 133, 16, 840, 63, 0, 2}
	oidECDHCofactorSHA224KDF = asn1.ObjectIdentifier{1, 3, 132, 1, 14, 0}
	oidECDHCofactorSHA256KDF = asn1.ObjectIdentifier{1, 3, 132, 1, 14, 1}
	oidECDHCofactorSHA384KDF = asn1.ObjectIdentifier{1, 3, 132, 1, 14, 2}
	oidECDHCofactorSHA512KDF = asn1.ObjectIdentifier{1, 3, 132, 1, 14, 3}
	oidECDHCofactorSHA1KDF   = asn1.ObjectIdentifier{1, 3, 133, 16, 840, 63, 0, 3}
)

type cmsEnvelopedData struct {
	Version              int
	RecipientInfos       []asn1.RawValue `asn1:"set"`
	EncryptedContentInfo cmsEncryptedContentInfo
}

type cmsKeyTransRecipientInfo struct {
	Version                int
	RID                    asn1.RawValue
	KeyEncryptionAlgorithm pkix.AlgorithmIdentifier
	EncryptedKey           []byte
}

type cmsEncryptedContentInfo struct {
	ContentType                asn1.ObjectIdentifier
	ContentEncryptionAlgorithm pkix.AlgorithmIdentifier
	EncryptedContent           asn1.RawValue `asn1:"optional,tag:0"`
}

type rsaesOAEPParams struct {
	HashAlgorithm    pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:0"`
	MaskGenAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:1"`
	PSourceAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:2"`
}

// buildPubKeyCrypt constructs the /Encrypt dictionary and file key for
// /Filter /Adobe.PubSec (/SubFilter /adbe.pkcs7.s5).
func buildPubKeyCrypt(recipients []Recipient, method EncryptionMethod) (*stdCrypt, error) {
	return buildPubKeyCryptEx(recipients, method, false, false, false)
}

func buildPubKeyCryptEx(recipients []Recipient, method EncryptionMethod, useOAEP, effOnly, macEnabled bool) (*stdCrypt, error) {
	if len(recipients) == 0 {
		return nil, errors.New("gopdf: public-key encryption requires at least one recipient")
	}
	seed := make([]byte, 20)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	aes256 := method == AES256 || method == AES256GCM
	envelopes := make([][]byte, 0, len(recipients))
	recipArr := make(Array, 0, len(recipients))
	for i, rec := range recipients {
		if rec.Certificate == nil {
			return nil, fmt.Errorf("gopdf: recipient %d has nil certificate", i)
		}
		p := permissionBits(rec.Permissions)
		if macEnabled && aes256 {
			// ISO/TS 32004:2024: permission bit 13 = 0 mandates MAC protection.
			p &^= 1 << 12
		}
		payload := make([]byte, 24)
		copy(payload[:20], seed)
		binary.BigEndian.PutUint32(payload[20:24], uint32(p))
		env, err := buildCMSEnvelopedDataEx(rec.Certificate, payload, aes256, useOAEP)
		if err != nil {
			return nil, fmt.Errorf("gopdf: recipient %d: %w", i, err)
		}
		envelopes = append(envelopes, env)
		recipArr = append(recipArr, String(env))
	}

	encryptMeta := !effOnly
	var (
		fileKey []byte
		v, r    int64
		cfm     Name
		keyLen  int64
		cm      cryptMethod
	)
	if aes256 {
		h := sha256.New()
		h.Write(seed)
		for _, env := range envelopes {
			h.Write(env)
		}
		if !encryptMeta {
			h.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF})
		}
		fileKey = h.Sum(nil)[:32]
		if method == AES256GCM {
			v, r, cfm, keyLen, cm = 6, 7, "AESV4", 32, cryptAESGCM
		} else {
			v, r, cfm, keyLen, cm = 5, 6, "AESV3", 32, cryptAESV3
		}
	} else {
		h := sha1.New()
		h.Write(seed)
		for _, env := range envelopes {
			h.Write(env)
		}
		if !encryptMeta {
			h.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF})
		}
		fileKey = h.Sum(nil)[:16]
		v, r, cfm, keyLen, cm = 4, 4, "AESV2", 16, cryptAESV2
	}

	authEvent := Name("DocOpen")
	stmF, strF := Name("DefaultCryptFilter"), Name("DefaultCryptFilter")
	stmMethod, strMethod := cm, cm
	if effOnly {
		authEvent = Name("EFOpen")
		stmF, strF = Name("Identity"), Name("Identity")
		stmMethod, strMethod = cryptNone, cryptNone
	}
	encDict := Dict{
		"Filter":    Name("Adobe.PubSec"),
		"SubFilter": Name("adbe.pkcs7.s5"),
		"V":         v,
		"StmF":      stmF,
		"StrF":      strF,
		"CF": Dict{
			"DefaultCryptFilter": Dict{
				"Type":            Name("CryptFilter"),
				"CFM":             cfm,
				"AuthEvent":       authEvent,
				"Length":          keyLen,
				"EncryptMetadata": encryptMeta,
				"Recipients":      recipArr,
			},
		},
	}
	if effOnly {
		encDict["EFF"] = Name("DefaultCryptFilter")
		encDict["EncryptMetadata"] = false
	}
	return &stdCrypt{
		key:             fileKey,
		r:               int(r),
		stmF:            stmMethod,
		strF:            strMethod,
		eff:             cm,
		encryptMetadata: encryptMeta,
		filters:         map[Name]cryptMethod{"Identity": cryptNone, "DefaultCryptFilter": cm},
		encDict:         encDict,
	}, nil
}

// buildCMSEnvelopedData creates a DER-encoded CMS ContentInfo wrapping an
// EnvelopedData encrypted for cert using RSA PKCS#1 v1.5 and AES-CBC.
func buildCMSEnvelopedData(cert *x509.Certificate, plaintext []byte, aes256 bool) ([]byte, error) {
	return buildCMSEnvelopedDataEx(cert, plaintext, aes256, false)
}

func buildCMSEnvelopedDataEx(cert *x509.Certificate, plaintext []byte, aes256, useOAEP bool) ([]byte, error) {
	cekLen := 16
	algOID := oidAES128CBC
	if aes256 {
		cekLen = 32
		algOID = oidAES256CBC
	}
	cek := make([]byte, cekLen)
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(cek); err != nil {
		return nil, err
	}
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}

	var (
		riRaw asn1.RawValue
		edVer int
		err   error
	)
	switch pub := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		var (
			encKey []byte
			keyAlg pkix.AlgorithmIdentifier
		)
		if useOAEP {
			encKey, err = rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, cek, nil)
			if err != nil {
				return nil, err
			}
			sha256Alg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
			mgf1Param, err := asn1.Marshal(sha256Alg)
			if err != nil {
				return nil, err
			}
			oaepParam, err := asn1.Marshal(struct {
				HashAlgorithm    pkix.AlgorithmIdentifier `asn1:"explicit,tag:0"`
				MaskGenAlgorithm pkix.AlgorithmIdentifier `asn1:"explicit,tag:1"`
			}{
				HashAlgorithm:    sha256Alg,
				MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgf1Param}},
			})
			if err != nil {
				return nil, err
			}
			keyAlg = pkix.AlgorithmIdentifier{Algorithm: oidRSAESOAEP, Parameters: asn1.RawValue{FullBytes: oaepParam}}
		} else {
			encKey, err = rsa.EncryptPKCS1v15(rand.Reader, pub, cek)
			if err != nil {
				return nil, err
			}
			keyAlg = pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue}
		}
		sidBytes, err := asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
			SerialNumber: cert.SerialNumber,
		})
		if err != nil {
			return nil, err
		}
		ktriBytes, err := asn1.Marshal(cmsKeyTransRecipientInfo{
			Version:                0,
			RID:                    asn1.RawValue{FullBytes: sidBytes},
			KeyEncryptionAlgorithm: keyAlg,
			EncryptedKey:           encKey,
		})
		if err != nil {
			return nil, err
		}
		riRaw = asn1.RawValue{FullBytes: ktriBytes}

	case *ecdsa.PublicKey:
		kariBytes, err := buildECDHKeyAgreeRecipientInfo(cert, pub, cek, aes256)
		if err != nil {
			return nil, err
		}
		riRaw = asn1.RawValue{FullBytes: kariBytes}
		edVer = 2 // RFC 5652 §6.1: version 2 for KeyAgreeRecipientInfo

	default:
		return nil, errors.New("public-key encryption requires an RSA or ECDSA (ECDH) certificate")
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	ivBytes, err := asn1.Marshal(iv)
	if err != nil {
		return nil, err
	}
	ed := cmsEnvelopedData{
		Version:        edVer,
		RecipientInfos: []asn1.RawValue{riRaw},
		EncryptedContentInfo: cmsEncryptedContentInfo{
			ContentType: oidData,
			ContentEncryptionAlgorithm: pkix.AlgorithmIdentifier{
				Algorithm:  algOID,
				Parameters: asn1.RawValue{FullBytes: ivBytes},
			},
			EncryptedContent: asn1.RawValue{
				FullBytes: append(derHeader(0x80, len(ciphertext)), ciphertext...),
			},
		},
	}
	edBytes, err := asn1.Marshal(ed)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(contentInfo{
		ContentType: oidEnvelopedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(edBytes)), edBytes...)},
	})
}

func isNilPrivateKey(key crypto.PrivateKey) bool {
	if key == nil {
		return true
	}
	v := reflect.ValueOf(key)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return false
}

// newPubKeyCrypt authenticates a /Filter /Adobe.PubSec encryption dictionary
// using r.pubCert and r.pubKeyDec.
func (r *Reader) newPubKeyCrypt(enc Dict) (*stdCrypt, error) {
	if isNilPrivateKey(r.pubKeyDec) {
		return nil, ErrCertificateRequired
	}
	v, _ := toInt(r.resolve(enc["V"]))
	c := &stdCrypt{encDict: enc}
	var recipArr Array
	encryptMetadata := true
	keyBytes := 16

	switch v {
	case 1, 2:
		c.stmF, c.strF = cryptRC4, cryptRC4
		c.r = 2
		if v == 1 {
			keyBytes = 5
		}
		if _, hasLen := enc["Length"]; hasLen {
			l, ok := toInt(r.resolve(enc["Length"]))
			if !ok || l < 40 || l > 128 || l%8 != 0 {
				return nil, fmt.Errorf("gopdf: invalid public-key encryption key length %d", l)
			}
			keyBytes = l / 8
		}
		recipArr, _ = r.resolve(enc["Recipients"]).(Array)
	case 4, 5, 6:
		cf, _ := r.resolve(enc["CF"]).(Dict)
		stmName, _ := r.resolve(enc["StmF"]).(Name)
		strName, _ := r.resolve(enc["StrF"]).(Name)
		effName, _ := r.resolve(enc["EFF"]).(Name)
		// ISO 32000-1/2 Table 20: /StmF and /StrF both default to /Identity.
		if stmName == "" {
			stmName = "Identity"
		}
		if strName == "" {
			strName = "Identity"
		}
		parsePubCF := func(d Dict) (cryptMethod, int, int, error) {
			if d["CFM"] == nil {
				return cryptNone, 4, 16, nil
			}
			cfm, ok := r.resolve(d["CFM"]).(Name)
			if !ok {
				return cryptNone, 0, 0, errors.New("gopdf: malformed public-key crypt filter /CFM")
			}
			switch cfm {
			case "None":
				return cryptNone, 4, 16, nil
			case "AESV3":
				return cryptAESV3, 6, 32, nil
			case "AESV4":
				return cryptAESGCM, 7, 32, nil
			case "AESGCM":
				return cryptAESGCM, 6, 32, nil
			case "AESV2":
				return cryptAESV2, 4, 16, nil
			case "V2":
				kb := 16
				if _, hasLen := d["Length"]; hasLen {
					l, ok := toInt(r.resolve(d["Length"]))
					if !ok || l <= 0 {
						return cryptNone, 0, 0, errors.New("gopdf: invalid public-key crypt filter /Length")
					}
					// /Length here may be bytes or bits.
					if l <= 32 {
						if l < 5 || l > 16 {
							return cryptNone, 0, 0, fmt.Errorf("gopdf: invalid public-key RC4 key length %d bytes", l)
						}
						kb = l
					} else {
						if l < 40 || l > 128 || l%8 != 0 {
							return cryptNone, 0, 0, fmt.Errorf("gopdf: invalid public-key RC4 key length %d bits", l)
						}
						kb = l / 8
					}
				}
				return cryptRC4, 4, kb, nil
			default:
				return cryptNone, 0, 0, fmt.Errorf("gopdf: unsupported public-key crypt filter method /%s", cfm)
			}
		}
		c.filters = map[Name]cryptMethod{"Identity": cryptNone}
		for name, raw := range cf {
			if fd, ok := r.resolve(raw).(Dict); ok {
				m, _, _, err := parsePubCF(fd)
				if err != nil {
					return nil, err
				}
				c.filters[name] = m
			}
		}
		// A filter name /CF does not define is an error rather than silently
		// no encryption (which would read ciphertext as content).
		for _, name := range []Name{stmName, strName, effName} {
			if _, ok := c.filters[name]; name != "" && !ok {
				return nil, fmt.Errorf("gopdf: unknown public-key crypt filter /%s", name)
			}
		}
		c.stmF = c.filters[stmName]
		c.strF = c.filters[strName]
		if effName != "" {
			c.eff = c.filters[effName]
		} else {
			c.eff = c.stmF
		}

		// Locate the primary crypt filter holding /Recipients by checking StmF,
		// StrF, EFF, and DefaultCryptFilter in order (ignoring Identity).
		var dcf Dict
		for _, cand := range []Name{stmName, strName, effName, "DefaultCryptFilter"} {
			if cand == "" || cand == "Identity" {
				continue
			}
			fd, ok := r.resolve(cf[cand]).(Dict)
			if !ok {
				continue
			}
			if arr, ok := r.resolve(fd["Recipients"]).(Array); ok && len(arr) > 0 {
				dcf = fd
				recipArr = arr
				break
			}
			if dcf == nil {
				dcf = fd
			}
		}
		if dcf != nil {
			if b, ok := r.resolve(dcf["EncryptMetadata"]).(bool); ok {
				encryptMetadata = b
			}
			var err error
			if _, c.r, keyBytes, err = parsePubCF(dcf); err != nil {
				return nil, err
			}
		} else {
			if v >= 6 {
				c.r, keyBytes = 7, 32
			} else if v == 5 {
				c.r, keyBytes = 6, 32
			} else {
				c.r, keyBytes = 4, 16
			}
		}
		if len(recipArr) == 0 {
			recipArr, _ = r.resolve(enc["Recipients"]).(Array)
		}
		if b, ok := r.resolve(enc["EncryptMetadata"]).(bool); ok {
			encryptMetadata = b
		}
	default:
		return nil, fmt.Errorf("gopdf: unsupported public-key encryption version V=%d", v)
	}
	if c.filters == nil {
		c.eff = c.stmF
		c.filters = map[Name]cryptMethod{"Identity": cryptNone, "DefaultCryptFilter": c.stmF}
	}
	c.encryptMetadata = encryptMetadata

	if len(recipArr) == 0 {
		return nil, errors.New("gopdf: public-key /Encrypt dictionary has no /Recipients")
	}

	rawRecips := make([][]byte, 0, len(recipArr))
	var seed []byte
	for _, entry := range recipArr {
		s, ok := r.resolve(entry).(String)
		if !ok {
			continue
		}
		raw := []byte(s)
		rawRecips = append(rawRecips, raw)
		if seed == nil {
			if plain, err := decryptCMSEnvelopedData(raw, r.pubCert, r.pubKeyDec); err == nil {
				if len(plain) == 24 || (v < 5 && len(plain) == 20) {
					seed = plain[:20]
					if len(plain) == 24 {
						c.recipPerms = binary.BigEndian.Uint32(plain[20:24])
						c.hasRecipPerms = true
					}
				}
			}
		}
	}
	if seed == nil {
		return nil, ErrCertificateRequired
	}

	if v >= 5 ||
		c.stmF == cryptAESV3 || c.stmF == cryptAESGCM ||
		c.strF == cryptAESV3 || c.strF == cryptAESGCM ||
		c.eff == cryptAESV3 || c.eff == cryptAESGCM {
		h := sha256.New()
		h.Write(seed)
		for _, rec := range rawRecips {
			h.Write(rec)
		}
		if !encryptMetadata {
			h.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF})
		}
		c.key = h.Sum(nil)[:32]
	} else {
		h := sha1.New()
		h.Write(seed)
		for _, rec := range rawRecips {
			h.Write(rec)
		}
		if !encryptMetadata {
			h.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF})
		}
		sum := h.Sum(nil)
		if keyBytes > len(sum) {
			keyBytes = len(sum)
		}
		c.key = sum[:keyBytes]
	}
	return c, nil
}

// decryptCMSEnvelopedData decrypts a DER-encoded CMS EnvelopedData using
// cert (optional filter) and key (RSA crypto.Decrypter or ECDH
// *ecdsa.PrivateKey / *ecdh.PrivateKey).
func decryptCMSEnvelopedData(blob []byte, cert *x509.Certificate, key crypto.PrivateKey) ([]byte, error) {
	if isNilPrivateKey(key) {
		return nil, ErrCertificateRequired
	}
	var ci contentInfo
	if _, err := asn1.Unmarshal(blob, &ci); err != nil {
		return nil, err
	}
	if !ci.ContentType.Equal(oidEnvelopedData) {
		return nil, errors.New("gopdf: CMS content is not EnvelopedData")
	}
	var ed cmsEnvelopedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &ed); err != nil {
		return nil, err
	}
	decKey, _ := key.(crypto.Decrypter)
	ecdhPriv := toECDHPrivateKey(key)

	var cek []byte
	for _, riRaw := range ed.RecipientInfos {
		// KeyAgreeRecipientInfo: [1] IMPLICIT SEQUENCE (RFC 5652 §6.2.2, ISO 32000-2 §7.6.5).
		if riRaw.Class == asn1.ClassContextSpecific && riRaw.Tag == 1 && ecdhPriv != nil {
			if k, err := decryptECDHKeyAgreeRecipientInfo(riRaw.Bytes, cert, ecdhPriv); err == nil {
				cek = k
				break
			}
			continue
		}
		// KeyTransRecipientInfo: UNIVERSAL SEQUENCE (RFC 5652 §6.2.1).
		if riRaw.Class != asn1.ClassUniversal || riRaw.Tag != asn1.TagSequence || decKey == nil {
			continue
		}
		var ktri cmsKeyTransRecipientInfo
		if _, err := asn1.Unmarshal(riRaw.FullBytes, &ktri); err != nil {
			continue
		}
		if cert != nil && !matchesRecipientID(cert, ktri.RID) {
			continue
		}
		var (
			decOpts      crypto.DecrypterOpts
			oaepFallback *rsa.OAEPOptions
		)
		if ktri.KeyEncryptionAlgorithm.Algorithm.Equal(oidRSAESOAEP) {
			oaepOpts, mgfExplicit, err := parseRSAOAEPParams(ktri.KeyEncryptionAlgorithm.Parameters)
			if err != nil {
				continue
			}
			decOpts = oaepOpts
			if !mgfExplicit && oaepOpts.Hash != crypto.SHA1 {
				oaepFallback = &rsa.OAEPOptions{
					Hash:    oaepOpts.Hash,
					MGFHash: oaepOpts.Hash,
					Label:   oaepOpts.Label,
				}
			}
		}
		k, err := decKey.Decrypt(rand.Reader, ktri.EncryptedKey, decOpts)
		if err != nil && oaepFallback != nil {
			k, err = decKey.Decrypt(rand.Reader, ktri.EncryptedKey, oaepFallback)
		}
		if err == nil {
			cek = k
			break
		}
	}
	if cek == nil {
		return nil, ErrCertificateRequired
	}

	eci := ed.EncryptedContentInfo
	var iv []byte
	if _, err := asn1.Unmarshal(eci.ContentEncryptionAlgorithm.Parameters.FullBytes, &iv); err != nil {
		return nil, err
	}
	ct := eci.EncryptedContent.Bytes
	var block cipher.Block
	var err error
	alg := eci.ContentEncryptionAlgorithm.Algorithm
	switch {
	case alg.Equal(oidAES128CBC), alg.Equal(oidAES192CBC), alg.Equal(oidAES256CBC):
		block, err = aes.NewCipher(cek)
	case alg.Equal(oidDESEDE3CBC):
		block, err = des.NewTripleDESCipher(cek)
	default:
		return nil, fmt.Errorf("gopdf: unsupported CMS content cipher %v", alg)
	}
	if err != nil {
		return nil, err
	}
	bs := block.BlockSize()
	if len(iv) != bs || len(ct) == 0 || len(ct)%bs != 0 {
		return nil, errors.New("gopdf: invalid CMS encrypted content length")
	}
	plain := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ct)
	return pkcs7Unpad(plain, bs)
}

func oaepDigestHash(oid asn1.ObjectIdentifier) (crypto.Hash, error) {
	if oid.Equal(oidSHA224) {
		return crypto.SHA224, nil
	}
	h, _, err := cmsDigestHash(oid)
	if err != nil {
		return 0, err
	}
	if !h.Available() {
		return 0, fmt.Errorf("gopdf: OAEP digest algorithm %v unavailable", oid)
	}
	return h, nil
}

// parseRSAOAEPParams parses RFC 3560 / RFC 8017 RSAES-OAEP-params, applying the
// RFC defaults (SHA-1 hash, MGF1-SHA-1, empty pSpecified label) when omitted.
// mgfExplicit reports whether MaskGenAlgorithm was explicitly present.
func parseRSAOAEPParams(raw asn1.RawValue) (*rsa.OAEPOptions, bool, error) {
	oaepHash := crypto.SHA1
	mgfHash := crypto.SHA1
	mgfExplicit := false
	var label []byte
	if len(raw.FullBytes) > 0 && raw.Tag != asn1.TagNull {
		var params rsaesOAEPParams
		if _, err := asn1.Unmarshal(raw.FullBytes, &params); err != nil {
			return nil, false, err
		}
		if len(params.HashAlgorithm.Algorithm) > 0 {
			h, err := oaepDigestHash(params.HashAlgorithm.Algorithm)
			if err != nil {
				return nil, false, err
			}
			oaepHash = h
		}
		if len(params.MaskGenAlgorithm.Algorithm) > 0 {
			mgfExplicit = true
			if !params.MaskGenAlgorithm.Algorithm.Equal(oidMGF1) {
				return nil, true, fmt.Errorf("gopdf: unsupported OAEP mask generation algorithm %v", params.MaskGenAlgorithm.Algorithm)
			}
			if len(params.MaskGenAlgorithm.Parameters.FullBytes) > 0 &&
				params.MaskGenAlgorithm.Parameters.Tag != asn1.TagNull {
				var mgfAlg pkix.AlgorithmIdentifier
				if _, err := asn1.Unmarshal(params.MaskGenAlgorithm.Parameters.FullBytes, &mgfAlg); err != nil {
					return nil, true, err
				}
				if len(mgfAlg.Algorithm) > 0 {
					h, err := oaepDigestHash(mgfAlg.Algorithm)
					if err != nil {
						return nil, true, err
					}
					mgfHash = h
				}
			}
		}
		if len(params.PSourceAlgorithm.Algorithm) > 0 {
			if !params.PSourceAlgorithm.Algorithm.Equal(oidPSpecified) {
				return nil, mgfExplicit, fmt.Errorf("gopdf: unsupported OAEP pSource algorithm %v", params.PSourceAlgorithm.Algorithm)
			}
			if len(params.PSourceAlgorithm.Parameters.FullBytes) > 0 {
				if _, err := asn1.Unmarshal(params.PSourceAlgorithm.Parameters.FullBytes, &label); err != nil {
					return nil, mgfExplicit, err
				}
			}
		}
	}
	return &rsa.OAEPOptions{
		Hash:    oaepHash,
		MGFHash: mgfHash,
		Label:   label,
	}, mgfExplicit, nil
}

func matchesRecipientID(cert *x509.Certificate, rid asn1.RawValue) bool {
	if rid.Class == asn1.ClassUniversal && rid.Tag == asn1.TagSequence {
		var ias issuerAndSerial
		if _, err := asn1.Unmarshal(rid.FullBytes, &ias); err == nil && ias.SerialNumber != nil {
			return cert.SerialNumber != nil &&
				cert.SerialNumber.Cmp(ias.SerialNumber) == 0 &&
				bytes.Equal(cert.RawIssuer, ias.Issuer.FullBytes)
		}
	} else if rid.Class == asn1.ClassContextSpecific && rid.Tag == 0 {
		return len(rid.Bytes) > 0 && bytes.Equal(cert.SubjectKeyId, rid.Bytes)
	}
	return false
}

// matchesKeyAgreeRecipientID matches RFC 5652 §6.2.2 KeyAgreeRecipientIdentifier:
// either IssuerAndSerialNumber (SEQUENCE) or rKeyId ([0] IMPLICIT RecipientKeyIdentifier
// SEQUENCE whose first field is subjectKeyIdentifier OCTET STRING).
func matchesKeyAgreeRecipientID(cert *x509.Certificate, rid asn1.RawValue) bool {
	if rid.Class == asn1.ClassContextSpecific && rid.Tag == 0 && rid.IsCompound {
		var ski []byte
		rest, err := asn1.Unmarshal(rid.Bytes, &ski)
		if err != nil || len(ski) == 0 {
			return false
		}
		// Validate any optional trailing date/other ASN.1 fields in the SEQUENCE.
		for len(rest) > 0 {
			var elem asn1.RawValue
			rest, err = asn1.Unmarshal(rest, &elem)
			if err != nil {
				return false
			}
		}
		return len(cert.SubjectKeyId) > 0 && bytes.Equal(cert.SubjectKeyId, ski)
	}
	return matchesRecipientID(cert, rid)
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("gopdf: invalid PKCS#7 padding")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, errors.New("gopdf: invalid PKCS#7 padding")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if data[i] != byte(pad) {
			return nil, errors.New("gopdf: invalid PKCS#7 padding")
		}
	}
	return data[:len(data)-pad], nil
}

// --- ECDH KeyAgreeRecipientInfo (RFC 5652 §6.2.2, RFC 5753, RFC 3394) ---

type cmsOriginatorPublicKey struct {
	Algorithm pkix.AlgorithmIdentifier
	PublicKey asn1.BitString
}

type cmsRecipientEncryptedKey struct {
	RID          asn1.RawValue
	EncryptedKey []byte
}

type cmsKeyAgreeRecipientInfo struct {
	Version                int
	Originator             asn1.RawValue `asn1:"explicit,tag:0"`
	UKM                    []byte        `asn1:"optional,explicit,tag:1"`
	KeyEncryptionAlgorithm pkix.AlgorithmIdentifier
	RecipientEncryptedKeys []cmsRecipientEncryptedKey
}

type eccCMSSharedInfo struct {
	KeyInfo     pkix.AlgorithmIdentifier
	EntityUInfo []byte `asn1:"optional,explicit,tag:0"`
	SuppPubInfo []byte `asn1:"explicit,tag:2"`
}

func ecdhCurveAndOID(c elliptic.Curve) (ecdh.Curve, asn1.ObjectIdentifier, error) {
	switch c {
	case elliptic.P256():
		return ecdh.P256(), oidNamedCurveP256, nil
	case elliptic.P384():
		return ecdh.P384(), oidNamedCurveP384, nil
	case elliptic.P521():
		return ecdh.P521(), oidNamedCurveP521, nil
	default:
		return nil, nil, errors.New("gopdf: unsupported elliptic curve for ECDH public-key encryption")
	}
}

func toECDHPrivateKey(key crypto.PrivateKey) *ecdh.PrivateKey {
	switch k := key.(type) {
	case *ecdh.PrivateKey:
		return k
	case *ecdsa.PrivateKey:
		if k == nil {
			return nil
		}
		if ek, err := k.ECDH(); err == nil {
			return ek
		}
	}
	return nil
}

func buildECDHKeyAgreeRecipientInfo(cert *x509.Certificate, pub *ecdsa.PublicKey, cek []byte, aes256 bool) ([]byte, error) {
	curve, curveOID, err := ecdhCurveAndOID(pub.Curve)
	if err != nil {
		return nil, err
	}
	recipPub, err := pub.ECDH()
	if err != nil {
		return nil, err
	}
	ephPriv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	sharedZ, err := ephPriv.ECDH(recipPub)
	if err != nil {
		return nil, err
	}
	wrapOID := oidAES128Wrap
	kekLen := 16
	if aes256 {
		wrapOID = oidAES256Wrap
		kekLen = 32
	}
	ukm := make([]byte, 16)
	if _, err := rand.Read(ukm); err != nil {
		return nil, err
	}
	kek, err := deriveECDHKEK(sharedZ, wrapOID, ukm, kekLen, sha256.New)
	if err != nil {
		return nil, err
	}
	wrappedKey, err := aesKeyWrap(kek, cek)
	if err != nil {
		return nil, err
	}
	curveParam, err := asn1.Marshal(curveOID)
	if err != nil {
		return nil, err
	}
	ephPubBytes := ephPriv.PublicKey().Bytes()
	origPKBytes, err := asn1.Marshal(cmsOriginatorPublicKey{
		Algorithm: pkix.AlgorithmIdentifier{
			Algorithm:  oidECPublicKey,
			Parameters: asn1.RawValue{FullBytes: curveParam},
		},
		PublicKey: asn1.BitString{Bytes: ephPubBytes, BitLength: len(ephPubBytes) * 8},
	})
	if err != nil {
		return nil, err
	}
	// Replace outer SEQUENCE tag (0x30) with [1] IMPLICIT (0xA1) for OriginatorIdentifierOrKey.originatorKey,
	// then wrap in [0] EXPLICIT (0xA0) because encoding/asn1 ignores tags on RawValue.FullBytes.
	origPKBytes[0] = 0xA1
	origWrapped := append(derHeader(0xA0, len(origPKBytes)), origPKBytes...)
	wrapAlgBytes, err := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: wrapOID})
	if err != nil {
		return nil, err
	}
	sidBytes, err := asn1.Marshal(issuerAndSerial{
		Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
		SerialNumber: cert.SerialNumber,
	})
	if err != nil {
		return nil, err
	}
	kari := cmsKeyAgreeRecipientInfo{
		Version:    3,
		Originator: asn1.RawValue{FullBytes: origWrapped},
		UKM:        ukm,
		KeyEncryptionAlgorithm: pkix.AlgorithmIdentifier{
			Algorithm:  oidECDHStdSHA256KDF,
			Parameters: asn1.RawValue{FullBytes: wrapAlgBytes},
		},
		RecipientEncryptedKeys: []cmsRecipientEncryptedKey{{
			RID:          asn1.RawValue{FullBytes: sidBytes},
			EncryptedKey: wrappedKey,
		}},
	}
	der, err := asn1.Marshal(kari)
	if err != nil {
		return nil, err
	}
	// Tag KeyAgreeRecipientInfo as [1] IMPLICIT (0xA1) in RecipientInfo CHOICE.
	der[0] = 0xA1
	return der, nil
}

func decryptECDHKeyAgreeRecipientInfo(kariContent []byte, cert *x509.Certificate, priv *ecdh.PrivateKey) ([]byte, error) {
	// Wrap IMPLICIT content back in UNIVERSAL SEQUENCE for asn1.Unmarshal.
	seq := append(derHeader(0x30, len(kariContent)), kariContent...)
	var kari cmsKeyAgreeRecipientInfo
	if _, err := asn1.Unmarshal(seq, &kari); err != nil {
		return nil, err
	}
	// Extract originator ephemeral public key ([1] IMPLICIT OriginatorPublicKey inside originator [0]).
	var origKeyRaw asn1.RawValue
	if _, err := asn1.Unmarshal(kari.Originator.Bytes, &origKeyRaw); err != nil {
		return nil, err
	}
	if origKeyRaw.Class != asn1.ClassContextSpecific || origKeyRaw.Tag != 1 {
		return nil, errors.New("gopdf: unsupported KeyAgree originator choice")
	}
	origSeq := append(derHeader(0x30, len(origKeyRaw.Bytes)), origKeyRaw.Bytes...)
	var origPK cmsOriginatorPublicKey
	if _, err := asn1.Unmarshal(origSeq, &origPK); err != nil {
		return nil, err
	}
	ephPub, err := priv.Curve().NewPublicKey(origPK.PublicKey.Bytes)
	if err != nil {
		return nil, err
	}
	sharedZ, err := priv.ECDH(ephPub)
	if err != nil {
		return nil, err
	}
	var (
		newHash  func() hash.Hash
		cofactor bool
	)
	kAlg := kari.KeyEncryptionAlgorithm.Algorithm
	switch {
	case kAlg.Equal(oidECDHStdSHA224KDF):
		newHash = sha256.New224
	case kAlg.Equal(oidECDHStdSHA256KDF):
		newHash = sha256.New
	case kAlg.Equal(oidECDHStdSHA384KDF):
		newHash = sha512.New384
	case kAlg.Equal(oidECDHStdSHA512KDF):
		newHash = sha512.New
	case kAlg.Equal(oidECDHStdSHA1KDF):
		newHash = sha1.New
	case kAlg.Equal(oidECDHCofactorSHA224KDF):
		newHash, cofactor = sha256.New224, true
	case kAlg.Equal(oidECDHCofactorSHA256KDF):
		newHash, cofactor = sha256.New, true
	case kAlg.Equal(oidECDHCofactorSHA384KDF):
		newHash, cofactor = sha512.New384, true
	case kAlg.Equal(oidECDHCofactorSHA512KDF):
		newHash, cofactor = sha512.New, true
	case kAlg.Equal(oidECDHCofactorSHA1KDF):
		newHash, cofactor = sha1.New, true
	default:
		return nil, fmt.Errorf("gopdf: unsupported ECDH key agreement algorithm %v", kAlg)
	}
	if cofactor && priv.Curve() != ecdh.P256() && priv.Curve() != ecdh.P384() && priv.Curve() != ecdh.P521() {
		return nil, errors.New("gopdf: cofactor ECDH is only supported for prime-order NIST curves P-256, P-384, and P-521")
	}
	var wrapAlg pkix.AlgorithmIdentifier
	if _, err := asn1.Unmarshal(kari.KeyEncryptionAlgorithm.Parameters.FullBytes, &wrapAlg); err != nil {
		return nil, err
	}
	kekLen := 16
	switch {
	case wrapAlg.Algorithm.Equal(oidAES128Wrap):
		kekLen = 16
	case wrapAlg.Algorithm.Equal(oidAES256Wrap):
		kekLen = 32
	default:
		return nil, fmt.Errorf("gopdf: unsupported ECDH key wrap algorithm %v", wrapAlg.Algorithm)
	}
	kek, err := deriveECDHKEK(sharedZ, wrapAlg.Algorithm, kari.UKM, kekLen, newHash)
	if err != nil {
		return nil, err
	}
	for _, rek := range kari.RecipientEncryptedKeys {
		if cert != nil && !matchesKeyAgreeRecipientID(cert, rek.RID) {
			continue
		}
		if cek, err := aesKeyUnwrap(kek, rek.EncryptedKey); err == nil {
			return cek, nil
		}
	}
	return nil, ErrCertificateRequired
}

func deriveECDHKEK(sharedZ []byte, wrapOID asn1.ObjectIdentifier, ukm []byte, kekLen int, newHash func() hash.Hash) ([]byte, error) {
	var suppPub [4]byte
	binary.BigEndian.PutUint32(suppPub[:], uint32(kekLen*8))
	sharedInfo, err := asn1.Marshal(eccCMSSharedInfo{
		KeyInfo:     pkix.AlgorithmIdentifier{Algorithm: wrapOID},
		EntityUInfo: ukm,
		SuppPubInfo: suppPub[:],
	})
	if err != nil {
		return nil, err
	}
	// ANSI X9.63 KDF (RFC 5753 §7.2).
	var out []byte
	for counter := uint32(1); len(out) < kekLen; counter++ {
		var ctr [4]byte
		binary.BigEndian.PutUint32(ctr[:], counter)
		h := newHash()
		h.Write(sharedZ)
		h.Write(ctr[:])
		h.Write(sharedInfo)
		out = append(out, h.Sum(nil)...)
	}
	return out[:kekLen], nil
}

// aesKeyWrap implements RFC 3394 §2.2.1 AES Key Wrap.
func aesKeyWrap(kek, plaintext []byte) ([]byte, error) {
	if len(plaintext) < 16 || len(plaintext)%8 != 0 {
		return nil, errors.New("gopdf: AES key wrap input must be a multiple of 8 bytes (>=16)")
	}
	blk, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	n := len(plaintext) / 8
	a := [8]byte{0xA6, 0xA6, 0xA6, 0xA6, 0xA6, 0xA6, 0xA6, 0xA6}
	r := make([][8]byte, n)
	for i := 0; i < n; i++ {
		copy(r[i][:], plaintext[i*8:(i+1)*8])
	}
	var buf [16]byte
	for j := 0; j < 6; j++ {
		for i := 0; i < n; i++ {
			copy(buf[:8], a[:])
			copy(buf[8:], r[i][:])
			blk.Encrypt(buf[:], buf[:])
			t := uint64(n*j + i + 1)
			v := binary.BigEndian.Uint64(buf[:8]) ^ t
			binary.BigEndian.PutUint64(a[:], v)
			copy(r[i][:], buf[8:])
		}
	}
	out := make([]byte, (n+1)*8)
	copy(out[:8], a[:])
	for i := 0; i < n; i++ {
		copy(out[(i+1)*8:(i+2)*8], r[i][:])
	}
	return out, nil
}

// aesKeyUnwrap implements RFC 3394 §2.2.2 AES Key Unwrap.
func aesKeyUnwrap(kek, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) < 24 || len(ciphertext)%8 != 0 {
		return nil, errors.New("gopdf: invalid AES key wrap ciphertext length")
	}
	blk, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	n := len(ciphertext)/8 - 1
	var a [8]byte
	copy(a[:], ciphertext[:8])
	r := make([][8]byte, n)
	for i := 0; i < n; i++ {
		copy(r[i][:], ciphertext[(i+1)*8:(i+2)*8])
	}
	var buf [16]byte
	for j := 5; j >= 0; j-- {
		for i := n - 1; i >= 0; i-- {
			t := uint64(n*j + i + 1)
			v := binary.BigEndian.Uint64(a[:]) ^ t
			binary.BigEndian.PutUint64(buf[:8], v)
			copy(buf[8:], r[i][:])
			blk.Decrypt(buf[:], buf[:])
			copy(a[:], buf[:8])
			copy(r[i][:], buf[8:])
		}
	}
	for _, b := range a {
		if b != 0xA6 {
			return nil, errors.New("gopdf: AES key unwrap integrity check failed")
		}
	}
	out := make([]byte, n*8)
	for i := 0; i < n; i++ {
		copy(out[i*8:(i+1)*8], r[i][:])
	}
	return out, nil
}
