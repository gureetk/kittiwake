package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// KeySize is the length of an index key in bytes.
const KeySize = 32

// Key is the secret that protects the index. Columns that hold mail content
// or addresses are encrypted with keys derived from it, and lookups on such
// columns go through keyed hashes, so that the database file alone reveals
// neither.
//
// The key is kept outside the database, in a file of its own. A Key never
// prints, logs or marshals its value.
type Key struct {
	b [KeySize]byte
}

// String hides the key. See Key.
func (Key) String() string { return "[index key]" }

// GoString hides the key. See Key.
func (k Key) GoString() string { return k.String() }

// LogValue hides the key. See Key.
func (k Key) LogValue() slog.Value { return slog.StringValue(k.String()) }

// MarshalText hides the key. See Key.
func (k Key) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

// NewKey returns a new random key.
func NewKey() Key {
	var k Key
	rand.Read(k.b[:]) // never fails, as documented
	return k
}

// ParseKey reads a key in the form Encode writes: 32 bytes in standard
// base64, alone on one line. Errors never contain any part of the text.
func ParseKey(text string) (Key, error) {
	text = strings.TrimSpace(text)
	raw, err := base64.StdEncoding.Strict().DecodeString(text)
	if err != nil || len(raw) != KeySize {
		return Key{}, errors.New("not an index key: expected 32 bytes in base64 on one line")
	}
	var k Key
	copy(k.b[:], raw)
	return k, nil
}

// Encode returns the key as it is kept in a file, without a line break.
func (k Key) Encode() string { return base64.StdEncoding.EncodeToString(k.b[:]) }

// WriteKeyFile creates a file holding a new key, readable by its owner only.
// It refuses to replace a file that exists, since the index cannot be read
// without the key it was made with.
func WriteKeyFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(NewKey().Encode() + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// sealer encrypts and decrypts column values and makes lookup hashes. Each
// job has its own key, derived from the index key.
type sealer struct {
	aead   cipher.AEAD
	lookup []byte
}

// sealVersion starts every sealed value, so that a later scheme can tell
// its values from these.
const sealVersion = 1

func newSealer(k Key) *sealer {
	enc, err := hkdf.Key(sha256.New, k.b[:], nil, "kittiwake index: sealing columns", 32)
	if err != nil {
		panic(err) // only for lengths that are out of range
	}
	look, err := hkdf.Key(sha256.New, k.b[:], nil, "kittiwake index: lookup hashes", 32)
	if err != nil {
		panic(err)
	}
	block, err := aes.NewCipher(enc)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &sealer{aead: aead, lookup: look}
}

// seal encrypts plain. context names where the value is kept, as in
// "emails.header/<account>/<id>": a value moved to another row or column
// cannot be opened there, so a copied value cannot pass itself off as
// another message's.
func (s *sealer) seal(plain []byte, context string) []byte {
	out := make([]byte, 1+s.aead.NonceSize(), 1+s.aead.NonceSize()+len(plain)+s.aead.Overhead())
	out[0] = sealVersion
	rand.Read(out[1:]) // never fails, as documented
	return s.aead.Seal(out, out[1:], plain, []byte(context))
}

// errSealed is what open reports for a value that does not open. It says
// nothing about the value.
var errSealed = errors.New("an encrypted value in the index does not match its key or its place")

// open decrypts a value made by seal with the same context.
func (s *sealer) open(sealed []byte, context string) ([]byte, error) {
	n := 1 + s.aead.NonceSize()
	if len(sealed) < n+s.aead.Overhead() || sealed[0] != sealVersion {
		return nil, errSealed
	}
	plain, err := s.aead.Open(nil, sealed[1:n], sealed[n:], []byte(context))
	if err != nil {
		return nil, errSealed
	}
	return plain, nil
}

// hash returns a lookup hash for value: the same input always gives the
// same hash, which lets the index find a row by a sealed value without
// keeping the value in the clear. domain keeps hashes of different kinds of
// value apart.
func (s *sealer) hash(domain, value string) []byte {
	m := hmac.New(sha256.New, s.lookup)
	m.Write([]byte(domain))
	m.Write([]byte{0})
	m.Write([]byte(value))
	return m.Sum(nil)[:16]
}

// keyCheck is stored in the index when it is made, and compared on every
// open, so that the wrong key is noticed at once and not as a stream of
// errors later.
func (s *sealer) keyCheck() []byte { return s.hash("key check", "") }
