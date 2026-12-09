package gopdf

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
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
		recipients: cp,
		method:     method,
	}
}

// OpenPublicKey opens a public-key encrypted PDF from disk using the
// recipient's certificate (may be nil to try all recipients) and private
// key (such as *rsa.PrivateKey).
func OpenPublicKey(path string, cert *x509.Certificate, key crypto.Decrypter) (*Reader, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := NewReaderPublicKey(data, cert, key)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, path)
	}
	return r, nil
}

// NewReaderPublicKey parses a public-key encrypted PDF held in memory.
func NewReaderPublicKey(data []byte, cert *x509.Certificate, key crypto.Decrypter) (*Reader, error) {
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

// --- CMS EnvelopedData ASN.1 structures (RFC 5652 §6) ---

var (
	oidEnvelopedData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 3}
	oidRSAESOAEP     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 7}
	oidAES128CBC     = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 2}
	oidAES192CBC     = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 22}
	oidAES256CBC     = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}
	oidDESEDE3CBC    = asn1.ObjectIdentifier{1, 2, 840, 113549, 3, 7}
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
	HashAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:0"`
}

// buildPubKeyCrypt constructs the /Encrypt dictionary and file key for
// /Filter /Adobe.PubSec (/SubFilter /adbe.pkcs7.s5).
func buildPubKeyCrypt(recipients []Recipient, method EncryptionMethod) (*stdCrypt, error) {
	if len(recipients) == 0 {
		return nil, errors.New("gopdf: public-key encryption requires at least one recipient")
	}
	seed := make([]byte, 20)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	aes256 := method == AES256
	envelopes := make([][]byte, 0, len(recipients))
	recipArr := make(Array, 0, len(recipients))
	for i, rec := range recipients {
		if rec.Certificate == nil {
			return nil, fmt.Errorf("gopdf: recipient %d has nil certificate", i)
		}
		payload := make([]byte, 24)
		copy(payload[:20], seed)
		binary.BigEndian.PutUint32(payload[20:24], uint32(permissionBits(rec.Permissions)))
		env, err := buildCMSEnvelopedData(rec.Certificate, payload, aes256)
		if err != nil {
			return nil, fmt.Errorf("gopdf: recipient %d: %w", i, err)
		}
		envelopes = append(envelopes, env)
		recipArr = append(recipArr, String(env))
	}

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
		fileKey = h.Sum(nil)[:32]
		v, r, cfm, keyLen, cm = 5, 6, "AESV3", 32, cryptAESV3
	} else {
		h := sha1.New()
		h.Write(seed)
		for _, env := range envelopes {
			h.Write(env)
		}
		fileKey = h.Sum(nil)[:16]
		v, r, cfm, keyLen, cm = 4, 4, "AESV2", 16, cryptAESV2
	}

	encDict := Dict{
		"Filter":    Name("Adobe.PubSec"),
		"SubFilter": Name("adbe.pkcs7.s5"),
		"V":         v,
		"StmF":      Name("DefaultCryptFilter"),
		"StrF":      Name("DefaultCryptFilter"),
		"CF": Dict{
			"DefaultCryptFilter": Dict{
				"Type":            Name("CryptFilter"),
				"CFM":             cfm,
				"AuthEvent":       Name("DocOpen"),
				"Length":          keyLen,
				"EncryptMetadata": true,
				"Recipients":      recipArr,
			},
		},
	}
	return &stdCrypt{
		key:             fileKey,
		r:               int(r),
		stmF:            cm,
		strF:            cm,
		encryptMetadata: true,
		encDict:         encDict,
	}, nil
}

// buildCMSEnvelopedData creates a DER-encoded CMS ContentInfo wrapping an
// EnvelopedData encrypted for cert using RSA PKCS#1 v1.5 and AES-CBC.
func buildCMSEnvelopedData(cert *x509.Certificate, plaintext []byte, aes256 bool) ([]byte, error) {
	rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("public-key encryption requires an RSA certificate")
	}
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
	encKey, err := rsa.EncryptPKCS1v15(rand.Reader, rsaPub, cek)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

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
		KeyEncryptionAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue},
		EncryptedKey:           encKey,
	})
	if err != nil {
		return nil, err
	}
	ivBytes, err := asn1.Marshal(iv)
	if err != nil {
		return nil, err
	}
	ed := cmsEnvelopedData{
		Version:        0,
		RecipientInfos: []asn1.RawValue{{FullBytes: ktriBytes}},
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

// newPubKeyCrypt authenticates a /Filter /Adobe.PubSec encryption dictionary
// using r.pubCert and r.pubKeyDec.
func (r *Reader) newPubKeyCrypt(enc Dict) (*stdCrypt, error) {
	if r.pubKeyDec == nil {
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
	case 4, 5:
		cf, _ := r.resolve(enc["CF"]).(Dict)
		lookup := func(key Name) (cryptMethod, int, int, Dict, error) {
			name, _ := r.resolve(enc[key]).(Name)
			if name == "" {
				if _, ok := r.resolve(cf["DefaultCryptFilter"]).(Dict); ok {
					name = "DefaultCryptFilter"
				} else {
					return cryptNone, 4, 0, nil, nil
				}
			}
			if name == "Identity" {
				return cryptNone, 4, 0, nil, nil
			}
			dcf, ok := r.resolve(cf[name]).(Dict)
			if !ok {
				return cryptNone, 0, 0, nil, fmt.Errorf("gopdf: unknown public-key crypt filter /%s", name)
			}
			if dcf["CFM"] == nil {
				return cryptNone, 4, 0, dcf, nil
			}
			cfm, ok := r.resolve(dcf["CFM"]).(Name)
			if !ok {
				return cryptNone, 0, 0, nil, errors.New("gopdf: malformed public-key crypt filter /CFM")
			}
			switch cfm {
			case "AESV3":
				return cryptAESV3, 6, 32, dcf, nil
			case "AESV2":
				return cryptAESV2, 4, 16, dcf, nil
			case "V2":
				kb := 16
				if _, hasLen := dcf["Length"]; hasLen {
					l, ok := toInt(r.resolve(dcf["Length"]))
					if !ok || l <= 0 {
						return cryptNone, 0, 0, nil, errors.New("gopdf: invalid public-key crypt filter /Length")
					}
					if l <= 32 {
						if l < 5 || l > 16 {
							return cryptNone, 0, 0, nil, fmt.Errorf("gopdf: invalid public-key RC4 key length %d bytes", l)
						}
						kb = l
					} else {
						if l < 40 || l > 128 || l%8 != 0 {
							return cryptNone, 0, 0, nil, fmt.Errorf("gopdf: invalid public-key RC4 key length %d bits", l)
						}
						kb = l / 8
					}
				}
				return cryptRC4, 4, kb, dcf, nil
			case "None":
				return cryptNone, 4, 0, dcf, nil
			default:
				return cryptNone, 0, 0, nil, fmt.Errorf("gopdf: unsupported public-key crypt filter method /%s", cfm)
			}
		}
		stmM, stmR, stmKB, stmDCF, err := lookup("StmF")
		if err != nil {
			return nil, err
		}
		strM, strR, strKB, strDCF, err := lookup("StrF")
		if err != nil {
			return nil, err
		}
		c.stmF = stmM
		c.strF = strM
		c.r = maxInt(stmR, strR)
		if kb := maxInt(stmKB, strKB); kb > 0 {
			keyBytes = kb
		}
		for _, dcf := range []Dict{stmDCF, strDCF} {
			if dcf == nil {
				continue
			}
			if b, ok := r.resolve(dcf["EncryptMetadata"]).(bool); ok {
				encryptMetadata = b
			}
			if len(recipArr) == 0 {
				recipArr, _ = r.resolve(dcf["Recipients"]).(Array)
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
			if plain, err := decryptCMSEnvelopedData(raw, r.pubCert, r.pubKeyDec); err == nil && len(plain) >= 20 {
				seed = plain[:20]
			}
		}
	}
	if seed == nil {
		return nil, ErrCertificateRequired
	}

	if c.stmF == cryptAESV3 || c.strF == cryptAESV3 || v == 5 {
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
// cert (optional filter) and key.
func decryptCMSEnvelopedData(blob []byte, cert *x509.Certificate, key crypto.Decrypter) ([]byte, error) {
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
	var cek []byte
	for _, riRaw := range ed.RecipientInfos {
		if riRaw.Class != asn1.ClassUniversal || riRaw.Tag != asn1.TagSequence {
			continue
		}
		var ktri cmsKeyTransRecipientInfo
		if _, err := asn1.Unmarshal(riRaw.FullBytes, &ktri); err != nil {
			continue
		}
		if cert != nil && !matchesRecipientID(cert, ktri.RID) {
			continue
		}
		var decOpts crypto.DecrypterOpts
		if ktri.KeyEncryptionAlgorithm.Algorithm.Equal(oidRSAESOAEP) {
			oaepHash := crypto.SHA1
			if len(ktri.KeyEncryptionAlgorithm.Parameters.FullBytes) > 0 {
				var params rsaesOAEPParams
				if _, err := asn1.Unmarshal(ktri.KeyEncryptionAlgorithm.Parameters.FullBytes, &params); err == nil &&
					len(params.HashAlgorithm.Algorithm) > 0 {
					if h, _, err := cmsDigestHash(params.HashAlgorithm.Algorithm); err == nil {
						oaepHash = h
					}
				}
			}
			decOpts = &rsa.OAEPOptions{Hash: oaepHash}
		}
		k, err := key.Decrypt(rand.Reader, ktri.EncryptedKey, decOpts)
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
