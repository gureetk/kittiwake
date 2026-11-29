// Package webpush encrypts push messages for one device, as RFC 8291
// describes: the "aes128gcm" content coding of RFC 8188, with a key agreed
// between a fresh key pair and the device's public key.
//
// A device that subscribes hands over two values: a P-256 public key and an
// authentication secret. Only the device holds the matching private key, so
// a message encrypted here can be read by the device alone, not by the push
// servers it passes through.
package webpush

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

const (
	// authLen is the length of the authentication secret. RFC 8291
	// section 3.2 makes it 16 octets.
	authLen = 16

	// saltLen is the length of the salt in the content coding header.
	saltLen = 16

	// publicLen is the length of an uncompressed P-256 public key.
	publicLen = 65

	// headerLen is the length of the content coding header Kittiwake
	// writes: the salt, the record size, the key's length and the key.
	headerLen = saltLen + 4 + 1 + publicLen

	// tagLen is the length of the AES-GCM authentication tag.
	tagLen = 16

	// recordSize is the record size written in the header. It is the one
	// RFC 8291 uses in its example, and leaves room for any message that
	// fits in a push.
	recordSize = 4096

	// MaxPlaintext is the longest message Encrypt accepts. Push servers
	// have to accept a body of 4096 octets (RFC 8030 section 7.2), and the
	// header, the padding delimiter and the tag take the rest.
	MaxPlaintext = recordSize - headerLen - 1 - tagLen
)

// Keys are what a device hands over to receive encrypted messages.
type Keys struct {
	// Public is the device's public key.
	Public *ecdh.PublicKey

	// Auth is the device's authentication secret.
	Auth []byte
}

// ParseKeys reads a device's keys in the form a JMAP client sends them:
// the uncompressed public key and the authentication secret, each in
// URL-safe base64. Padding is accepted but not required, as clients differ.
func ParseKeys(public, auth string) (Keys, error) {
	pub, err := decode(public)
	if err != nil {
		return Keys{}, errors.New("the public key is not URL-safe base64")
	}
	key, err := ecdh.P256().NewPublicKey(pub)
	if err != nil || len(pub) != publicLen {
		return Keys{}, errors.New("the public key is not an uncompressed P-256 key")
	}
	secret, err := decode(auth)
	if err != nil {
		return Keys{}, errors.New("the authentication secret is not URL-safe base64")
	}
	if len(secret) != authLen {
		return Keys{}, fmt.Errorf("the authentication secret has %d octets, not %d", len(secret), authLen)
	}
	return Keys{Public: key, Auth: secret}, nil
}

// decode reads URL-safe base64 with or without padding. The standard
// alphabet is accepted too, since a client that gets it wrong loses
// nothing by it.
func decode(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	if strings.ContainsAny(s, "+/") {
		return base64.RawStdEncoding.DecodeString(s)
	}
	return base64.RawURLEncoding.DecodeString(s)
}

// Encrypt encrypts message for the device with keys. Each call uses a new
// key pair and salt, so two messages never share a key.
//
// The result is the body to post, with the header
// "Content-Encoding: aes128gcm".
func Encrypt(keys Keys, message []byte) ([]byte, error) {
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encrypt(keys, message, private, salt)
}

// encrypt does the work of Encrypt with the key pair and salt given, so
// that tests can check it against the RFC's example.
func encrypt(keys Keys, message []byte, private *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	switch {
	case keys.Public == nil || len(keys.Auth) != authLen:
		return nil, errors.New("the device's keys are incomplete")
	case len(message) > MaxPlaintext:
		return nil, fmt.Errorf("the message has %d octets; at most %d fit in a push", len(message), MaxPlaintext)
	}
	shared, err := private.ECDH(keys.Public)
	if err != nil {
		return nil, err
	}
	public := private.PublicKey().Bytes()
	cek, nonce, err := derive(shared, keys.Auth, keys.Public.Bytes(), public, salt)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(cek)
	if err != nil {
		return nil, err
	}

	body := make([]byte, headerLen, headerLen+len(message)+1+tagLen)
	copy(body, salt)
	binary.BigEndian.PutUint32(body[saltLen:], recordSize)
	body[saltLen+4] = publicLen
	copy(body[saltLen+5:], public)

	// A single record, so it is also the last: the padding delimiter is 2
	// (RFC 8188 section 2). No padding follows it.
	record := make([]byte, 0, len(message)+1)
	record = append(record, message...)
	record = append(record, 2)
	return gcm.Seal(body, nonce, record, nil), nil
}

// Decrypt reverses Encrypt for the holder of the device's private key.
// Kittiwake never receives push messages; Decrypt is here for tests, which
// play the device.
func Decrypt(private *ecdh.PrivateKey, auth, body []byte) ([]byte, error) {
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

	shared, err := private.ECDH(sender)
	if err != nil {
		return nil, err
	}
	cek, nonce, err := derive(shared, auth, private.PublicKey().Bytes(), sender.Bytes(), salt)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(cek)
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

// derive computes the content encryption key and nonce from the shared
// secret, as RFC 8291 section 3.4 and RFC 8188 section 2.2 describe.
// devicePublic and senderPublic are uncompressed keys.
func derive(shared, auth, devicePublic, senderPublic, salt []byte) (cek, nonce []byte, err error) {
	info := make([]byte, 0, len("WebPush: info")+1+2*publicLen)
	info = append(info, "WebPush: info"...)
	info = append(info, 0)
	info = append(info, devicePublic...)
	info = append(info, senderPublic...)
	ikm, err := hkdf.Key(sha256.New, shared, auth, string(info), 32)
	if err != nil {
		return nil, nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, nil, err
	}
	if cek, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16); err != nil {
		return nil, nil, err
	}
	if nonce, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12); err != nil {
		return nil, nil, err
	}
	return cek, nonce, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
