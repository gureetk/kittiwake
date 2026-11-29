package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const valid = `
[[account]]
name = "personal"
imap = "imap.example.org:993"
username = "me@example.org"
password_file = "/etc/kittiwake/personal.pass"
`

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	want := []Account{{
		Name:         "personal",
		IMAP:         "imap.example.org:993",
		Username:     "me@example.org",
		PasswordFile: "/etc/kittiwake/personal.pass",
		Watch:        []string{"INBOX"},
	}}
	if !reflect.DeepEqual(cfg.Accounts, want) {
		t.Errorf("got %+v, want %+v", cfg.Accounts, want)
	}
}

func TestParseWatch(t *testing.T) {
	cfg, err := Parse([]byte(valid + `watch = ["inbox", "Lists/Go", "Entwürfe"]` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"INBOX", "Lists/Go", "Entwürfe"}
	if got := cfg.Accounts[0].Watch; !reflect.DeepEqual(got, want) {
		t.Errorf("watch = %q, want %q", got, want)
	}
}

func TestParseWake(t *testing.T) {
	const push = "[push]\nallowed_hosts = [\"ntfy.example.org\", \"192.0.2.10:8443\"]\n"

	tests := []struct {
		name    string
		wake    string
		enabled bool
	}{
		{"no section", "", false},
		{"section with a file", "[account.wake]\nurl_file = \"personal.wake-url\"\n", true},
		{"section with a variable", "[account.wake]\nurl_env = \"WAKE_URL\"\n", true},
		{"switched on", "[account.wake]\nenabled = true\nurl_file = \"personal.wake-url\"\n", true},
		{"switched off", "[account.wake]\nenabled = false\nurl_file = \"personal.wake-url\"\n", false},
		{"switched off and left empty", "[account.wake]\nenabled = false\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(push + valid + tt.wake))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Accounts[0].WakeEnabled(); got != tt.enabled {
				t.Errorf("WakeEnabled() = %v, want %v", got, tt.enabled)
			}
			if want := []string{"ntfy.example.org", "192.0.2.10:8443"}; !reflect.DeepEqual(cfg.Push.AllowedHosts, want) {
				t.Errorf("allowed_hosts = %q, want %q", cfg.Push.AllowedHosts, want)
			}
		})
	}
}

func TestWakeAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wake-url")
	if err := os.WriteFile(path, []byte("https://ntfy.example.org/up123?up=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Wake{URLFile: path}.Address()
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://ntfy.example.org/up123?up=1"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	t.Setenv("KITTIWAKE_TEST_WAKE_URL", "https://ntfy.example.org/up456?up=1")
	got, err = Wake{URLEnv: "KITTIWAKE_TEST_WAKE_URL"}.Address()
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://ntfy.example.org/up456?up=1"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestParseNotify(t *testing.T) {
	tests := []struct {
		name    string
		notify  string
		enabled bool
		content string
		token   bool
	}{
		{"no section", "", false, "", false},
		{"section with a file", "[account.notify]\nurl_file = \"personal.ntfy-url\"\n", true, "none", false},
		{"section with a variable", "[account.notify]\nurl_env = \"NTFY_URL\"\n", true, "none", false},
		{"switched on", "[account.notify]\nenabled = true\nurl_file = \"personal.ntfy-url\"\n", true, "none", false},
		{"switched off", "[account.notify]\nenabled = false\nurl_file = \"personal.ntfy-url\"\n", false, "", false},
		{"switched off and left empty", "[account.notify]\nenabled = false\n", false, "", false},
		{"switched off with a mistake in it", "[account.notify]\nenabled = false\ncontent = \"everything\"\n", false, "everything", false},
		{"showing nothing", "[account.notify]\nurl_file = \"u\"\ncontent = \"none\"\n", true, "none", false},
		{"showing the sender", "[account.notify]\nurl_file = \"u\"\ncontent = \"sender\"\n", true, "sender", false},
		{"showing sender and subject", "[account.notify]\nurl_file = \"u\"\ncontent = \"sender+subject\"\n", true, "sender+subject", false},
		{"token in a file", "[account.notify]\nurl_file = \"u\"\ntoken_file = \"personal.ntfy-token\"\n", true, "none", true},
		{"token in a variable", "[account.notify]\nurl_file = \"u\"\ntoken_env = \"NTFY_TOKEN\"\n", true, "none", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(valid + tt.notify))
			if err != nil {
				t.Fatal(err)
			}
			acct := cfg.Accounts[0]
			if got := acct.NotifyEnabled(); got != tt.enabled {
				t.Errorf("NotifyEnabled() = %v, want %v", got, tt.enabled)
			}
			if acct.Notify == nil {
				return
			}
			if got := acct.Notify.Content; got != tt.content {
				t.Errorf("content = %q, want %q", got, tt.content)
			}
			if tt.enabled && acct.Notify.Level().String() != tt.content {
				t.Errorf("Level() = %v, want %s", acct.Notify.Level(), tt.content)
			}
			if got := acct.Notify.HasToken(); got != tt.token {
				t.Errorf("HasToken() = %v, want %v", got, tt.token)
			}
		})
	}
}

func TestNotifyAddressAndToken(t *testing.T) {
	dir := t.TempDir()
	urlFile, tokenFile := filepath.Join(dir, "ntfy-url"), filepath.Join(dir, "ntfy-token")
	if err := os.WriteFile(urlFile, []byte("https://ntfy.example.org/mail\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("tk_fromafile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITTIWAKE_TEST_NTFY_URL", "https://ntfy.example.org/other")
	t.Setenv("KITTIWAKE_TEST_NTFY_TOKEN", "tk_fromavariable")

	tests := []struct {
		notify             Notify
		wantURL, wantToken string
	}{
		{Notify{URLFile: urlFile, TokenFile: tokenFile}, "https://ntfy.example.org/mail", "tk_fromafile"},
		{Notify{URLEnv: "KITTIWAKE_TEST_NTFY_URL", TokenEnv: "KITTIWAKE_TEST_NTFY_TOKEN"}, "https://ntfy.example.org/other", "tk_fromavariable"},
	}
	for _, tt := range tests {
		if got, err := tt.notify.Address(); err != nil || got != tt.wantURL {
			t.Errorf("Address() = %q, %v, want %q", got, err, tt.wantURL)
		}
		if got, err := tt.notify.Token(); err != nil || got != tt.wantToken {
			t.Errorf("Token() = %q, %v, want %q", got, err, tt.wantToken)
		}
	}

	if _, err := (Notify{URLFile: filepath.Join(dir, "missing")}).Address(); err == nil {
		t.Error("no error for an address file that is missing")
	}
}

func TestExampleFileIsValid(t *testing.T) {
	if _, err := Load(filepath.Join("..", "..", "kittiwake.example.toml")); err != nil {
		t.Fatal(err)
	}
}

func TestParseRejects(t *testing.T) {
	account := func(lines ...string) string {
		return "[[account]]\n" + strings.Join(lines, "\n") + "\n"
	}
	const (
		name = `name = "personal"`
		imap = `imap = "imap.example.org:993"`
		user = `username = "me@example.org"`
		pass = `password_file = "/etc/kittiwake/personal.pass"`
	)

	tests := []struct {
		name  string
		input string
		want  string // must appear in the error
	}{
		{"empty file", "", "no [[account]]"},
		{"broken syntax", "[[account]\n", "toml: line"},
		{"wrong type", account(name, imap, user, pass, `watch = "INBOX"`), "watch"},
		{"single brackets", "[account]\n" + name + "\n", "double brackets"},
		{"misspelt key", account(name, imap, user, `pasword_file = "x"`), "unknown setting: account.pasword_file"},
		{"unknown table", valid + "[server]\ndata_dir = \"/var/lib/kittiwake\"\n", "unknown setting: server"},
		{"unknown wake setting", valid + "[account.wake]\nurl = \"https://ntfy.example.org/up123\"\n", "unknown setting: account.wake.url"},
		{"wake without an address", valid + "[account.wake]\n", "wake: one of url_file or url_env is required"},
		{"wake with two addresses", valid + "[account.wake]\nurl_file = \"a\"\nurl_env = \"B\"\n", "wake: set only one of"},
		{"wake with a bad variable name", valid + "[account.wake]\nurl_env = \"WAKE URL\"\n", "wake: url_env is not a valid"},
		{"unknown notify setting", valid + "[account.notify]\nurl_file = \"u\"\npriority = 5\n", "unknown setting: account.notify.priority"},
		{"notify with the address written in", valid + "[account.notify]\nurl = \"https://ntfy.example.org/mail\"\n", "unknown setting: account.notify.url"},
		{"notify with the token written in", valid + "[account.notify]\nurl_file = \"u\"\ntoken = \"tk_s3cret\"\n", "unknown setting: account.notify.token"},
		{"notify without an address", valid + "[account.notify]\n", "notify: one of url_file or url_env is required"},
		{"notify with two addresses", valid + "[account.notify]\nurl_file = \"a\"\nurl_env = \"B\"\n", "notify: set only one of url_file and url_env"},
		{"notify with a bad variable name", valid + "[account.notify]\nurl_env = \"NTFY URL\"\n", "notify: url_env is not a valid"},
		{"notify with two tokens", valid + "[account.notify]\nurl_file = \"u\"\ntoken_file = \"a\"\ntoken_env = \"B\"\n", "notify: set only one of token_file and token_env"},
		{"notify with a bad token variable name", valid + "[account.notify]\nurl_file = \"u\"\ntoken_env = \"NTFY-TOKEN\"\n", "notify: token_env is not a valid"},
		{"notify with unknown content", valid + "[account.notify]\nurl_file = \"u\"\ncontent = \"everything\"\n", `notify: content: it must be "none", "sender" or "sender+subject"`},
		{"notify with content in capitals", valid + "[account.notify]\nurl_file = \"u\"\ncontent = \"Sender\"\n", "notify: content: it must be"},
		{"notify with content of the wrong type", valid + "[account.notify]\nurl_file = \"u\"\ncontent = true\n", "content"},
		{"allowed host with a scheme", "[push]\nallowed_hosts = [\"https://ntfy.example.org\"]\n" + valid, "push: allowed_hosts"},
		{"allowed host with a wildcard", "[push]\nallowed_hosts = [\"*.example.org\"]\n" + valid, "wildcards are not supported"},
		{"empty allowed host", "[push]\nallowed_hosts = [\"\"]\n" + valid, "push: allowed_hosts"},
		{"password in the file", account(name, imap, user, `password = "hunter2"`), "unknown setting: account.password"},
		{"no name", account(imap, user, pass), "account 1: name is required"},
		{"bad name", account(`name = "My Mail"`, imap, user, pass), "name must be"},
		{"no server", account(name, user, pass), "imap is required"},
		{"server without port", account(name, `imap = "imap.example.org"`, user, pass), "not host:port"},
		{"server without host", account(name, `imap = ":993"`, user, pass), "no host"},
		{"port zero", account(name, `imap = "imap.example.org:0"`, user, pass), "no valid port"},
		{"port out of range", account(name, `imap = "imap.example.org:70000"`, user, pass), "no valid port"},
		{"named port", account(name, `imap = "imap.example.org:imaps"`, user, pass), "no valid port"},
		{"no username", account(name, imap, pass), "username is required"},
		{"no password source", account(name, imap, user), "one of password_file or password_env"},
		{"two password sources", account(name, imap, user, pass, `password_env = "MAIL_PASSWORD"`), "only one of"},
		{"bad variable name", account(name, imap, user, `password_env = "MAIL PASSWORD"`), "not a valid environment variable"},
		{"no folders", account(name, imap, user, pass, `watch = []`), "lists no folders"},
		{"empty folder", account(name, imap, user, pass, `watch = [""]`), "empty folder name"},
		{"folder twice", account(name, imap, user, pass, `watch = ["INBOX", "inbox"]`), "more than once"},
		{"folder with line break", account(name, imap, user, pass, `watch = ["a\nb"]`), "control character"},
		{"two accounts", valid + account(`name = "work"`, imap, user, pass), "only one [[account]]"},
		{"same name twice", valid + valid, "used more than once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

func TestParseReportsEveryProblem(t *testing.T) {
	_, err := Parse([]byte("[[account]]\n"))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"name is required", "imap is required", "username is required", "password_file or password_env"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
}

func TestUnknownSettingDoesNotEchoItsValue(t *testing.T) {
	_, err := Parse([]byte(valid + `password = "hunter2"` + "\n"))
	if err == nil {
		t.Fatal("accepted")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error repeats the value: %v", err)
	}
}

func TestLoadResolvesSecretFilesNextToTheConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kittiwake.toml")
	absolute := filepath.Join(t.TempDir(), "personal.pass")

	tests := []struct {
		setting string
		want    string
	}{
		{"personal.pass", filepath.Join(dir, "personal.pass")},
		{"secrets/personal.pass", filepath.Join(dir, "secrets", "personal.pass")},
		{absolute, absolute},
	}
	for _, tt := range tests {
		content := fmt.Sprintf("[[account]]\nname = \"personal\"\nimap = \"imap.example.org:993\"\n"+
			"username = \"me@example.org\"\npassword_file = %q\n[account.wake]\nurl_file = %q\n"+
			"[account.notify]\nurl_file = %q\ntoken_file = %q\n", tt.setting, tt.setting, tt.setting, tt.setting)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Accounts[0].PasswordFile; got != tt.want {
			t.Errorf("password_file %q became %q, want %q", tt.setting, got, tt.want)
		}
		if got := cfg.Accounts[0].Wake.URLFile; got != tt.want {
			t.Errorf("wake url_file %q became %q, want %q", tt.setting, got, tt.want)
		}
		if got := cfg.Accounts[0].Notify.URLFile; got != tt.want {
			t.Errorf("notify url_file %q became %q, want %q", tt.setting, got, tt.want)
		}
		if got := cfg.Accounts[0].Notify.TokenFile; got != tt.want {
			t.Errorf("notify token_file %q became %q, want %q", tt.setting, got, tt.want)
		}
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Fatal("no error for a missing file")
	}
}

func TestPasswordFromFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
		wantErr string
	}{
		{"plain", "correct horse", "correct horse", ""},
		{"trailing line break", "correct horse\n", "correct horse", ""},
		{"windows line break", "correct horse\r\n", "correct horse", ""},
		{"spaces are kept", " correct horse \n", " correct horse ", ""},
		{"empty", "", "", "is empty"},
		{"only a line break", "\n", "", "is empty"},
		{"two lines", "correct horse\nbattery staple\n", "", "alone on one line"},
		{"too large", strings.Repeat("x", maxSecretSize+1), "", "larger than"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "secret")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := Account{PasswordFile: path}.Password()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one mentioning %q", err, tt.wantErr)
				}
				if secret := strings.TrimSpace(tt.content); secret != "" && strings.Contains(err.Error(), secret) {
					t.Errorf("error repeats the secret: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPasswordFileMissing(t *testing.T) {
	_, err := Account{PasswordFile: filepath.Join(t.TempDir(), "missing")}.Password()
	if err == nil {
		t.Fatal("no error for a missing file")
	}
}

func TestPasswordIsReadEveryTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	acct := Account{PasswordFile: path}
	for _, want := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := acct.Password()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestPasswordFromEnvironment(t *testing.T) {
	acct := Account{PasswordEnv: "KITTIWAKE_TEST_PASSWORD"}

	t.Setenv("KITTIWAKE_TEST_PASSWORD", "correct horse")
	got, err := acct.Password()
	if err != nil {
		t.Fatal(err)
	}
	if got != "correct horse" {
		t.Errorf("got %q", got)
	}

	t.Setenv("KITTIWAKE_TEST_PASSWORD", "")
	if _, err := acct.Password(); err == nil {
		t.Error("no error for an empty variable")
	}
}

func TestWarnsAboutWorldReadableSecret(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes do not describe access on Windows")
	}
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("correct horse"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Accounts: []Account{{Name: "personal", PasswordFile: path}}}

	if w := cfg.Warnings(); len(w) != 0 {
		t.Errorf("warned about a private file: %q", w)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	w := cfg.Warnings()
	if len(w) != 1 || !strings.Contains(w[0], "every user") {
		t.Errorf("warnings = %q, want one about the file mode", w)
	}

	// The wake address is a secret too.
	wakeFile := filepath.Join(t.TempDir(), "wake-url")
	if err := os.WriteFile(wakeFile, []byte("https://ntfy.example.org/up123"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wakeFile, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Accounts[0].Wake = &Wake{URLFile: wakeFile}
	if w := cfg.Warnings(); len(w) != 2 || !strings.Contains(w[1], wakeFile) {
		t.Errorf("warnings = %q, want a second one about the wake address file", w)
	}

	// So are the address notifications go to and the token that goes with it.
	cfg.Accounts[0].Wake = nil
	cfg.Accounts[0].Notify = &Notify{URLFile: wakeFile, TokenFile: path}
	if w := cfg.Warnings(); len(w) != 3 || !strings.Contains(w[1], wakeFile) || !strings.Contains(w[2], path) {
		t.Errorf("warnings = %q, want one each about the password, the notification address and the token", w)
	}
	off := false
	cfg.Accounts[0].Notify.Enabled = &off
	if w := cfg.Warnings(); len(w) != 1 {
		t.Errorf("warnings = %q, want only the one about the password once notifications are off", w)
	}
}
