package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const jmapSection = `
[jmap]
listen = "127.0.0.1:8080"
public_url = "https://mail.example.org"
index = "index.db"
index_key_file = "index.key"
`

func TestParseJMAP(t *testing.T) {
	cfg, err := Parse([]byte(jmapSection + valid + `
  [account.jmap]
  name = "Me"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JMAP == nil || cfg.JMAP.Listen != "127.0.0.1:8080" || cfg.JMAP.PublicURL != "https://mail.example.org" {
		t.Fatalf("jmap %+v", cfg.JMAP)
	}
	a := cfg.Accounts[0]
	if !a.JMAPEnabled() || a.JMAP.Name != "Me" {
		t.Errorf("account %+v", a.JMAP)
	}

	off, err := Parse([]byte(jmapSection + valid + "  [account.jmap]\n  enabled = false\n"))
	if err != nil || off.Accounts[0].JMAPEnabled() {
		t.Errorf("a parked section: %v, %v", err, off.Accounts[0].JMAP)
	}
	none, err := Parse([]byte(valid))
	if err != nil || none.Accounts[0].JMAPEnabled() || none.JMAP != nil {
		t.Errorf("no section: %v", err)
	}
	// Every interface, for a container.
	if _, err := Parse([]byte(strings.Replace(jmapSection, "127.0.0.1:8080", ":8080", 1) + valid)); err != nil {
		t.Errorf("listen on every interface: %v", err)
	}
}

func TestParseJMAPRejects(t *testing.T) {
	tests := map[string]string{
		"an account without the server": valid + "  [account.jmap]\n",
		"no listen":                     strings.Replace(jmapSection, `listen = "127.0.0.1:8080"`, "", 1) + valid,
		"a listen without a port":       strings.Replace(jmapSection, "127.0.0.1:8080", "127.0.0.1", 1) + valid,
		"a listen with port 0":          strings.Replace(jmapSection, "127.0.0.1:8080", "127.0.0.1:0", 1) + valid,
		"plain http":                    strings.Replace(jmapSection, "https://", "http://", 1) + valid,
		"no public address":             strings.Replace(jmapSection, `public_url = "https://mail.example.org"`, "", 1) + valid,
		"a public address with a query": strings.Replace(jmapSection, "mail.example.org", "mail.example.org/?a=b", 1) + valid,
		"no index":                      strings.Replace(jmapSection, `index = "index.db"`, "", 1) + valid,
		"no key":                        strings.Replace(jmapSection, `index_key_file = "index.key"`, "", 1) + valid,
		"two keys":                      jmapSection + `index_key_env = "KEY"` + "\n" + valid,
		"an unknown setting":            jmapSection + "listener = \"x\"\n" + valid,
		"an unknown account setting":    jmapSection + valid + "  [account.jmap]\n  identity = \"x\"\n",
	}
	for name, text := range tests {
		if _, err := Parse([]byte(text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestJMAPFilesNextToTheConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kittiwake.toml")
	if err := os.WriteFile(path, []byte(jmapSection+valid), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JMAP.Index != filepath.Join(dir, "index.db") || cfg.JMAP.IndexKeyFile != filepath.Join(dir, "index.key") {
		t.Errorf("paths %+v", cfg.JMAP)
	}
	if err := os.WriteFile(cfg.JMAP.IndexKeyFile, []byte("a key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	key, err := cfg.JMAP.IndexKey()
	if err != nil || key != "a key" {
		t.Errorf("key %q, %v", key, err)
	}
	if runtime.GOOS != "windows" {
		warnings := cfg.Warnings()
		if len(warnings) != 1 || !strings.Contains(warnings[0], "index.key") {
			t.Errorf("warnings %q", warnings)
		}
	}
}

func TestJMAPPushWarnings(t *testing.T) {
	served := jmapSection + valid + "  [account.jmap]\n"
	cfg, err := Parse([]byte(served))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JMAP.AllowPlaintextPush {
		t.Error("plain push messages allowed by default")
	}
	if w := cfg.Warnings(); len(w) != 1 || !strings.Contains(w[0], "allowed_hosts") {
		t.Errorf("no allowed hosts: %q", w)
	}

	allowed := "[push]\nallowed_hosts = [\"ntfy.example.org\"]\n" + served
	if cfg, err = Parse([]byte(allowed)); err != nil {
		t.Fatal(err)
	}
	if w := cfg.Warnings(); len(w) != 0 {
		t.Errorf("warnings %q", w)
	}

	plain := strings.Replace(allowed, "[jmap]\n", "[jmap]\nallow_plaintext_push = true\n", 1)
	if cfg, err = Parse([]byte(plain)); err != nil {
		t.Fatal(err)
	}
	if !cfg.JMAP.AllowPlaintextPush {
		t.Error("allow_plaintext_push not read")
	}
	if w := cfg.Warnings(); len(w) != 1 || !strings.Contains(w[0], "unencrypted") {
		t.Errorf("plain push messages: %q", w)
	}

	// With JMAP switched off for every account, there is nothing to warn of.
	if cfg, err = Parse([]byte(jmapSection + valid + "  [account.jmap]\n  enabled = false\n")); err != nil {
		t.Fatal(err)
	}
	if w := cfg.Warnings(); len(w) != 0 {
		t.Errorf("JMAP off: %q", w)
	}
}
