package pushtest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

// Decrypt reads a push message as the device would, with its private key
// and authentication secret: it reverses webpush.Encrypt, following
// RFC 8291 and the "aes128gcm" content coding of RFC 8188. Kittiwake never
// receives push messages, so only tests, which play the device, need it.
func Decrypt(private *ecdh.PrivateKey, auth, body []byte) ([]byte, error) {
	const saltLen, tagLen = 16, 16
	if len(body) < saltLen+5 {
		return nil, errors.New("the body is shorter than its header")
	}
	salt := body[:saltLen]
	rs := binary.BigEndian.Uint32(body[saltLen:])
	idLen := int(body[saltLen+4])
	if len(body) < saltLen+5+idLen {
		return nil, errors.New("the body is shorter than its header")
	}
	sender, err := ecdh.P256().NewPublicKey(body[saltLen+5 : saltLen+5+idLen])
	if err != nil {
		return nil, errors.New("the header does not carry the sender's public key")
	}
	record := body[saltLen+5+idLen:]
	if len(record) > int(rs) || len(record) <= tagLen {
		return nil, errors.New("the body is not a single record")
	}

	// The key and nonce, as RFC 8291 section 3.4 and RFC 8188 section 2.2
	// derive them.
	shared, err := private.ECDH(sender)
	if err != nil {
		return nil, err
	}
	info := append([]byte("WebPush: info"), 0)
	info = append(info, private.PublicKey().Bytes()...)
	info = append(info, sender.Bytes()...)
	ikm, err := hkdf.Key(sha256.New, shared, auth, string(info), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, record, nil)
	if err != nil {
		return nil, errors.New("the body does not decrypt with these keys")
	}
	// Strip padding: zeros after the delimiter, which must be 2 in the
	// last record.
	end := len(plain) - 1
	for end >= 0 && plain[end] == 0 {
		end--
	}
	if end < 0 || plain[end] != 2 {
		return nil, errors.New("the record does not end as a last record should")
	}
	return plain[:end], nil
}
