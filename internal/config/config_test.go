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
		{"unknown table", valid + "[push]\nallowed_hosts = []\n", "unknown setting: push"},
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

func TestLoadResolvesPasswordFileNextToTheConfiguration(t *testing.T) {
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
			"username = \"me@example.org\"\npassword_file = %q\n", tt.setting)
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
}
