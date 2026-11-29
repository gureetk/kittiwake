// Package config loads and checks Kittiwake's configuration file.
//
// The file never holds secrets. It names a file or an environment variable
// for each one, and the secret is read from there when it is needed.
package config

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// maxSecretSize bounds how much of a secret file is read. A password is a
// few dozen bytes; anything much larger is the wrong file.
const maxSecretSize = 4096

// Config is the content of the configuration file.
type Config struct {
	Accounts []Account `toml:"account"`
}

// Account describes one mailbox to watch.
type Account struct {
	// Name labels the account in logs. It is chosen by the operator and is
	// never sent to the mail server.
	Name string `toml:"name"`

	// IMAP is the mail server as host:port. The connection uses TLS from the
	// first byte, which is normally port 993.
	IMAP string `toml:"imap"`

	// Username is the login name for the mailbox.
	Username string `toml:"username"`

	// PasswordFile and PasswordEnv say where the password is kept: a file
	// holding it alone on one line, or an environment variable. Exactly one
	// of them must be set.
	PasswordFile string `toml:"password_file"`
	PasswordEnv  string `toml:"password_env"`

	// Watch lists the folders to watch. Each one holds its own connection
	// to the server. It defaults to the inbox.
	Watch []string `toml:"watch"`
}

var (
	accountNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	envNameRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Load reads and checks the configuration file at path. A relative
// password_file is taken from the directory the configuration file is in,
// so that the pair can be moved together and does not depend on where the
// program was started.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i := range cfg.Accounts {
		acct := &cfg.Accounts[i]
		if acct.PasswordFile != "" && !filepath.IsAbs(acct.PasswordFile) {
			acct.PasswordFile = filepath.Join(filepath.Dir(path), acct.PasswordFile)
		}
	}
	return cfg, nil
}

// Parse checks configuration data and fills in defaults.
//
// Settings it does not know are an error, so a misspelt key cannot silently
// turn into a default.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	meta, err := toml.Decode(string(data), &cfg)
	if err != nil {
		// The likeliest slip gets a plainer message than the parser's.
		var single struct {
			Account map[string]any `toml:"account"`
		}
		if _, err := toml.Decode(string(data), &single); err == nil && single.Account != nil {
			return nil, errors.New("[account] must be written with double brackets: [[account]]")
		}
		return nil, err
	}
	if unknown := meta.Undecoded(); len(unknown) > 0 {
		names := make([]string, len(unknown))
		for i, key := range unknown {
			names[i] = key.String()
		}
		return nil, fmt.Errorf("unknown setting: %s", strings.Join(names, ", "))
	}
	if err := cfg.check(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// check validates the whole configuration and reports every problem it
// finds, so they can be fixed in one pass.
func (c *Config) check() error {
	if len(c.Accounts) == 0 {
		return errors.New("no [[account]] is configured")
	}

	var errs []error
	if len(c.Accounts) > 1 {
		errs = append(errs, errors.New("only one [[account]] is supported for now"))
	}
	seen := make(map[string]bool)
	for i := range c.Accounts {
		acct := &c.Accounts[i]
		label := fmt.Sprintf("account %d", i+1)
		if acct.Name != "" {
			label = fmt.Sprintf("account %q", acct.Name)
		}
		if seen[acct.Name] && acct.Name != "" {
			errs = append(errs, fmt.Errorf("%s: name is used more than once", label))
		}
		seen[acct.Name] = true
		for _, err := range acct.check() {
			errs = append(errs, fmt.Errorf("%s: %w", label, err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return problems(errs)
}

// problems is a list of configuration errors that are reported together.
type problems []error

func (p problems) Error() string {
	if len(p) == 1 {
		return p[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d problems:", len(p))
	for _, err := range p {
		b.WriteString("\n  " + err.Error())
	}
	return b.String()
}

// check validates one account and fills in its defaults.
func (a *Account) check() []error {
	var errs []error

	switch {
	case a.Name == "":
		errs = append(errs, errors.New("name is required"))
	case !accountNameRE.MatchString(a.Name):
		errs = append(errs, errors.New("name must be 1 to 32 characters from a-z, 0-9, hyphen and underscore, starting with a letter or digit"))
	}

	if a.IMAP == "" {
		errs = append(errs, errors.New("imap is required, as host:port"))
	} else if err := checkHostPort(a.IMAP); err != nil {
		errs = append(errs, fmt.Errorf("imap: %w", err))
	}

	switch {
	case a.Username == "":
		errs = append(errs, errors.New("username is required"))
	case hasControlChar(a.Username):
		errs = append(errs, errors.New("username contains a control character"))
	}

	switch {
	case a.PasswordFile == "" && a.PasswordEnv == "":
		errs = append(errs, errors.New("one of password_file or password_env is required"))
	case a.PasswordFile != "" && a.PasswordEnv != "":
		errs = append(errs, errors.New("set only one of password_file and password_env"))
	case a.PasswordEnv != "" && !envNameRE.MatchString(a.PasswordEnv):
		errs = append(errs, errors.New("password_env is not a valid environment variable name"))
	}

	if a.Watch == nil {
		a.Watch = []string{"INBOX"}
	}
	if len(a.Watch) == 0 {
		errs = append(errs, errors.New("watch lists no folders"))
	}
	seen := make(map[string]bool)
	for i, folder := range a.Watch {
		// IMAP treats the inbox name as case-insensitive, and only that name.
		if strings.EqualFold(folder, "INBOX") {
			folder = "INBOX"
			a.Watch[i] = folder
		}
		switch {
		case folder == "":
			errs = append(errs, errors.New("watch contains an empty folder name"))
		case hasControlChar(folder):
			errs = append(errs, fmt.Errorf("watch: folder %q contains a control character", folder))
		case seen[folder]:
			errs = append(errs, fmt.Errorf("watch: folder %q is listed more than once", folder))
		}
		seen[folder] = true
	}

	return errs
}

func checkHostPort(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%q is not host:port", addr)
	}
	if host == "" {
		return fmt.Errorf("%q has no host", addr)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("%q has no valid port", addr)
	}
	return nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// Password returns the account's password, reading it from its source on
// every call so that a changed secret is picked up without a restart.
//
// Errors name the source but never contain any part of the secret.
func (a Account) Password() (string, error) {
	if a.PasswordEnv != "" {
		value := os.Getenv(a.PasswordEnv)
		if value == "" {
			return "", fmt.Errorf("environment variable %s is not set", a.PasswordEnv)
		}
		return value, nil
	}
	return readSecretFile(a.PasswordFile)
}

// readSecretFile reads a secret kept alone in a file. One trailing line
// break is dropped, since editors and echo add one.
func readSecretFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxSecretSize+1))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	if len(data) > maxSecretSize {
		return "", fmt.Errorf("%s is larger than %d bytes", path, maxSecretSize)
	}

	secret := strings.TrimSuffix(string(data), "\n")
	secret = strings.TrimSuffix(secret, "\r")
	switch {
	case secret == "":
		return "", fmt.Errorf("%s is empty", path)
	case strings.ContainsAny(secret, "\r\n\x00"):
		return "", fmt.Errorf("%s must hold the secret alone on one line", path)
	}
	return secret, nil
}

// Warnings lists settings that work but deserve a second look.
func (c *Config) Warnings() []string {
	var warnings []string
	if runtime.GOOS == "windows" {
		return warnings // file modes there say nothing about who can read a file
	}
	for _, acct := range c.Accounts {
		if acct.PasswordFile == "" {
			continue
		}
		info, err := os.Stat(acct.PasswordFile)
		if err != nil {
			continue // Password reports unreadable files
		}
		if info.Mode().Perm()&0o004 != 0 {
			warnings = append(warnings, fmt.Sprintf(
				"account %q: %s can be read by every user on this machine (mode %04o); chmod 600 is safer",
				acct.Name, acct.PasswordFile, info.Mode().Perm()))
		}
	}
	return warnings
}
