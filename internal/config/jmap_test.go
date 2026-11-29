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

func TestJMAPAddresses(t *testing.T) {
	cfg, err := Parse([]byte(jmapSection + valid + "  [account.jmap]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Accounts[0].JMAP.Addresses; len(got) != 1 || got[0] != cfg.Accounts[0].Username {
		t.Errorf("default addresses %q", got)
	}
	cfg, err = Parse([]byte(jmapSection + valid + "  [account.jmap]\n  addresses = [\"me@example.org\", \"*@example.net\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Accounts[0].JMAP.Addresses; len(got) != 2 || got[1] != "*@example.net" {
		t.Errorf("addresses %q", got)
	}
	cfg, err = Parse([]byte(jmapSection + valid + "  [account.jmap]\n  addresses = []\n"))
	if err != nil || len(cfg.Accounts[0].JMAP.Addresses) != 0 {
		t.Errorf("no addresses: %v, %q", err, cfg.Accounts[0].JMAP.Addresses)
	}
	cfg, err = Parse([]byte(jmapSection + strings.Replace(valid, `username = "me@example.org"`, `username = "me"`, 1) + "  [account.jmap]\n"))
	if err != nil || len(cfg.Accounts[0].JMAP.Addresses) != 0 {
		t.Errorf("a username that is no address: %v, %q", err, cfg.Accounts[0].JMAP.Addresses)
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
		"a name with a line break":      jmapSection + valid + "  [account.jmap]\n  name = \"Me\\nBcc: x\"\n",
		"an address without a domain":   jmapSection + valid + "  [account.jmap]\n  addresses = [\"me@\"]\n",
		"an address with a space":       jmapSection + valid + "  [account.jmap]\n  addresses = [\"me @example.org\"]\n",
		"an address with brackets":      jmapSection + valid + "  [account.jmap]\n  addresses = [\"<me@example.org>\"]\n",
		"a wildcard domain":             jmapSection + valid + "  [account.jmap]\n  addresses = [\"*@*.example.org\"]\n",
		"an address twice":              jmapSection + valid + "  [account.jmap]\n  addresses = [\"me@example.org\", \"ME@example.org\"]\n",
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

// withSMTP is valid with a submission server.
var withSMTP = strings.Replace(valid, "imap = \"imap.example.org:993\"\n", "imap = \"imap.example.org:993\"\nsmtp = \"smtp.example.org:465\"\n", 1)

func TestSMTP(t *testing.T) {
	cfg, err := Parse([]byte(jmapSection + withSMTP + "  [account.jmap]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Accounts[0]; a.SMTP != "smtp.example.org:465" || a.SMTPTLS != "" {
		t.Errorf("account %+v", a)
	}
	for _, mode := range []string{"implicit", "starttls"} {
		text := strings.Replace(jmapSection+withSMTP, "smtp = \"smtp.example.org:465\"\n", "smtp = \"smtp.example.org:2525\"\nsmtp_tls = \""+mode+"\"\n", 1)
		if cfg, err := Parse([]byte(text)); err != nil || cfg.Accounts[0].SMTPTLS != mode {
			t.Errorf("smtp_tls %q: %v", mode, err)
		}
	}
	for name, text := range map[string]string{
		"no port":            strings.Replace(withSMTP, "smtp.example.org:465", "smtp.example.org", 1),
		"no host":            strings.Replace(withSMTP, "smtp.example.org:465", ":465", 1),
		"an unknown TLS":     strings.Replace(withSMTP, "smtp = \"smtp.example.org:465\"\n", "smtp = \"smtp.example.org:465\"\nsmtp_tls = \"none\"\n", 1),
		"TLS without server": strings.Replace(valid, "imap = \"imap.example.org:993\"\n", "imap = \"imap.example.org:993\"\nsmtp_tls = \"starttls\"\n", 1),
	} {
		if _, err := Parse([]byte(text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// A JMAP account that cannot send, and a server for an account that
	// does not use it, are worth a warning.
	cfg, err = Parse([]byte("[push]\nallowed_hosts = [\"ntfy.example.org\"]\n" + jmapSection + valid + "  [account.jmap]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Warnings(); len(w) != 1 || !strings.Contains(w[0], "cannot send") {
		t.Errorf("no smtp: %q", w)
	}
	cfg, err = Parse([]byte(withSMTP))
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Warnings(); len(w) != 1 || !strings.Contains(w[0], "only used in JMAP mode") {
		t.Errorf("smtp without JMAP: %q", w)
	}
}

func TestJMAPPushWarnings(t *testing.T) {
	served := jmapSection + withSMTP + "  [account.jmap]\n"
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
