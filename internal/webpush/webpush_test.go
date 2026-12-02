package webpush

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/gureetk/kittiwake/internal/pushtest"
)

// The example in RFC 8291 section 5, with the intermediate values of its
// appendix A.
const (
	rfcMessage    = "When I grow up, I want to be a watermelon"
	rfcAuth       = "BTBZMqHH6r4Tts7J_aSIgg"
	rfcUAPrivate  = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
	rfcUAPublic   = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	rfcASPrivate  = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"
	rfcASPublic   = "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
	rfcSalt       = "DGv6ra1nlYgDCS1FRnbzlw"
	rfcECDHSecret = "kyrL1jIIOHEzg3sM2ZWRHDRB62YACZhhSlknJ672kSs"
	rfcCEK        = "oIhVW04MRdy2XN9CiKLxTg"
	rfcNonce      = "4h_95klXJ5E_qnoN"
	rfcBody       = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
)

func b64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func private(t *testing.T, s string) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.P256().NewPrivateKey(b64(t, s))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRFCExample(t *testing.T) {
	keys, err := ParseKeys(rfcUAPublic, rfcAuth)
	if err != nil {
		t.Fatal(err)
	}
	as := private(t, rfcASPrivate)
	if got := base64.RawURLEncoding.EncodeToString(as.PublicKey().Bytes()); got != rfcASPublic {
		t.Fatalf("sender public key %s, want %s", got, rfcASPublic)
	}

	shared, err := as.ECDH(keys.Public)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(shared, b64(t, rfcECDHSecret)) {
		t.Errorf("shared secret differs from the RFC's")
	}
	cek, nonce, err := derive(shared, keys.Auth, keys.Public.Bytes(), as.PublicKey().Bytes(), b64(t, rfcSalt))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cek, b64(t, rfcCEK)) {
		t.Errorf("content encryption key differs from the RFC's")
	}
	if !bytes.Equal(nonce, b64(t, rfcNonce)) {
		t.Errorf("nonce differs from the RFC's")
	}

	body, err := encrypt(keys, []byte(rfcMessage), as, b64(t, rfcSalt))
	if err != nil {
		t.Fatal(err)
	}
	if got := base64.RawURLEncoding.EncodeToString(body); got != rfcBody {
		t.Errorf("body\n%s\nwant\n%s", got, rfcBody)
	}

	plain, err := pushtest.Decrypt(private(t, rfcUAPrivate), keys.Auth, b64(t, rfcBody))
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != rfcMessage {
		t.Errorf("decrypted %q", plain)
	}
}

// device makes a key pair and secret, as a phone would when subscribing.
func device(t *testing.T) (*ecdh.PrivateKey, Keys) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, authLen)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	return priv, Keys{Public: priv.PublicKey(), Auth: auth}
}

func TestRoundTrip(t *testing.T) {
	priv, keys := device(t)
	for _, n := range []int{0, 1, 100, MaxPlaintext} {
		message := bytes.Repeat([]byte{'x'}, n)
		body, err := Encrypt(keys, message)
		if err != nil {
			t.Fatalf("%d octets: %v", n, err)
		}
		if len(body) != headerLen+n+1+tagLen {
			t.Errorf("%d octets became a body of %d", n, len(body))
		}
		if len(body) > recordSize {
			t.Errorf("%d octets became a body of %d, more than a push server has to take", n, len(body))
		}
		plain, err := pushtest.Decrypt(priv, keys.Auth, body)
		if err != nil {
			t.Fatalf("%d octets: %v", n, err)
		}
		if !bytes.Equal(plain, message) {
			t.Errorf("%d octets came back as %d", n, len(plain))
		}
	}

	if _, err := Encrypt(keys, make([]byte, MaxPlaintext+1)); err == nil {
		t.Error("a message too long for a push was encrypted")
	}
}

func TestFreshKeys(t *testing.T) {
	_, keys := device(t)
	a, err := Encrypt(keys, []byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Encrypt(keys, []byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a[:headerLen], b[:headerLen]) || bytes.Equal(a[headerLen:], b[headerLen:]) {
		t.Error("two messages shared a salt, a key or a ciphertext")
	}
}

func TestOnlyTheDeviceReads(t *testing.T) {
	_, keys := device(t)
	other, otherKeys := device(t)
	body, err := Encrypt(keys, []byte("for one device"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pushtest.Decrypt(other, otherKeys.Auth, body); err == nil {
		t.Error("another device's key decrypted the message")
	}

	priv, keys := device(t)
	body, err = Encrypt(keys, []byte("for one device"))
	if err != nil {
		t.Fatal(err)
	}
	wrongAuth := bytes.Clone(keys.Auth)
	wrongAuth[0] ^= 1
	if _, err := pushtest.Decrypt(priv, wrongAuth, body); err == nil {
		t.Error("the wrong authentication secret decrypted the message")
	}
	body[len(body)-1] ^= 1
	if _, err := pushtest.Decrypt(priv, keys.Auth, body); err == nil {
		t.Error("a changed body decrypted")
	}
}

func TestParseKeys(t *testing.T) {
	padded := func(s string) string {
		for len(s)%4 != 0 {
			s += "="
		}
		return s
	}
	std := func(s string) string {
		return strings.NewReplacer("-", "+", "_", "/").Replace(s)
	}
	for _, form := range []struct {
		name         string
		public, auth string
	}{
		{"unpadded", rfcUAPublic, rfcAuth},
		{"padded", padded(rfcUAPublic), padded(rfcAuth)},
		{"standard alphabet", padded(std(rfcUAPublic)), padded(std(rfcAuth))},
	} {
		keys, err := ParseKeys(form.public, form.auth)
		if err != nil {
			t.Errorf("%s: %v", form.name, err)
			continue
		}
		if !bytes.Equal(keys.Public.Bytes(), b64(t, rfcUAPublic)) || !bytes.Equal(keys.Auth, b64(t, rfcAuth)) {
			t.Errorf("%s: keys read wrongly", form.name)
		}
	}

	compressed := b64(t, rfcUAPublic)[:33]
	compressed[0] = 2
	for _, bad := range []struct {
		name         string
		public, auth string
	}{
		{"empty public key", "", rfcAuth},
		{"empty secret", rfcUAPublic, ""},
		{"not base64", "not a key!", rfcAuth},
		{"compressed key", base64.RawURLEncoding.EncodeToString(compressed), rfcAuth},
		{"point not on the curve", base64.RawURLEncoding.EncodeToString(append([]byte{4}, make([]byte, 64)...)), rfcAuth},
		{"short secret", rfcUAPublic, base64.RawURLEncoding.EncodeToString(make([]byte, 15))},
		{"long secret", rfcUAPublic, base64.RawURLEncoding.EncodeToString(make([]byte, 17))},
	} {
		if _, err := ParseKeys(bad.public, bad.auth); err == nil {
			t.Errorf("%s: accepted", bad.name)
		}
	}
}

func TestDecryptRejectsMalformed(t *testing.T) {
	priv, keys := device(t)
	body, err := Encrypt(keys, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{
		"empty":          nil,
		"header only":    body[:headerLen],
		"short key":      append(append(bytes.Clone(body[:saltLen+4]), 70), body[saltLen+5:]...),
		"cut off record": body[:len(body)-1],
	} {
		if _, err := pushtest.Decrypt(priv, keys.Auth, b); err == nil {
			t.Errorf("%s: decrypted", name)
		}
	}
}
