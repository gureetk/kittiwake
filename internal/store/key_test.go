package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestKeyRoundTrip(t *testing.T) {
	k := NewKey()
	text := k.Encode()
	if len(text) != 44 {
		t.Fatalf("encoded key is %d characters, want 44", len(text))
	}
	got, err := ParseKey(text + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if got != k {
		t.Fatal("the key read back differs")
	}
	if NewKey() == k {
		t.Fatal("two new keys are the same")
	}
}

func TestParseKeyRefuses(t *testing.T) {
	short := NewKey().Encode()[:40]
	for _, text := range []string{"", "not base64 at all!", short, NewKey().Encode() + "AAAA", "aGVsbG8="} {
		_, err := ParseKey(text)
		if err == nil {
			t.Errorf("ParseKey(%q) succeeded", text)
			continue
		}
		if text != "" && strings.Contains(err.Error(), text) {
			t.Errorf("the error repeats the text: %v", err)
		}
	}
}

// A key must not show up wherever a value can be printed.
func TestKeyHidesItself(t *testing.T) {
	k := NewKey()
	secret := k.Encode()
	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, nil))
	logger.Info("x", "key", k, "nested", struct{ K Key }{k})
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "key", k)
	js, err := json.Marshal(struct{ K Key }{k})
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{
		fmt.Sprint(k), fmt.Sprintf("%v %+v %#v %s", k, k, k, k), fmt.Sprintf("%x", k.b[:4]),
		logged.String(), string(js),
	} {
		if strings.Contains(out, secret) || strings.Contains(out, fmt.Sprint(k.b[:])) {
			t.Errorf("the key shows in %q", out)
		}
	}
}

func TestWriteKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.key")
	if err := WriteKeyFile(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseKey(string(data)); err != nil {
		t.Fatalf("the file does not hold a key: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("mode %04o, want 0600", mode)
		}
	}
	if err := WriteKeyFile(path); err == nil {
		t.Fatal("an existing key file was replaced")
	}
	again, _ := os.ReadFile(path)
	if !bytes.Equal(again, data) {
		t.Fatal("the existing key file changed")
	}
}

func TestSealer(t *testing.T) {
	s := newSealer(NewKey())
	plain := []byte("Subject: lunch on friday")
	sealed := s.seal(plain, "emails.header/1/e1")
	if bytes.Contains(sealed, plain) || bytes.Contains(sealed, []byte("lunch")) {
		t.Fatal("the sealed value contains the plain text")
	}
	if again := s.seal(plain, "emails.header/1/e1"); bytes.Equal(again, sealed) {
		t.Fatal("sealing the same value twice gave the same bytes")
	}
	got, err := s.open(sealed, "emails.header/1/e1")
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open = %q, %v", got, err)
	}

	// A value that is moved to another row, changed, or opened with another
	// key does not open.
	if _, err := s.open(sealed, "emails.header/1/e2"); err == nil {
		t.Error("a value opened in another row")
	}
	for i := range sealed {
		bent := bytes.Clone(sealed)
		bent[i] ^= 1
		if _, err := s.open(bent, "emails.header/1/e1"); err == nil {
			t.Fatalf("a value with byte %d changed opened", i)
		}
	}
	if _, err := newSealer(NewKey()).open(sealed, "emails.header/1/e1"); err == nil {
		t.Error("a value opened with another key")
	}
	if _, err := s.open(sealed[:5], "emails.header/1/e1"); err == nil {
		t.Error("a cut-off value opened")
	}
	if err := func() error { _, err := s.open(nil, "x"); return err }(); err == nil || strings.Contains(err.Error(), "lunch") {
		t.Errorf("open(nil) = %v", err)
	}
}

func TestSealerHash(t *testing.T) {
	k := NewKey()
	a, b := newSealer(k), newSealer(k)
	if !bytes.Equal(a.hash("message-id", "x@example.org"), b.hash("message-id", "x@example.org")) {
		t.Fatal("the same key and value gave different hashes")
	}
	if bytes.Equal(a.hash("message-id", "x@example.org"), a.hash("folder", "x@example.org")) {
		t.Fatal("hashes of different kinds of value are the same")
	}
	if bytes.Equal(a.hash("message-id", "x@example.org"), newSealer(NewKey()).hash("message-id", "x@example.org")) {
		t.Fatal("different keys gave the same hash")
	}
	if bytes.Equal(a.hash("ab", "c"), a.hash("a", "bc")) {
		t.Fatal("the kind and the value run together")
	}
}
