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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/gureetk/kittiwake/internal/notify"
	"github.com/gureetk/kittiwake/internal/push"
)

// maxSecretSize bounds how much of a secret file is read. A password or a
// push address is short; anything much larger is the wrong file.
const maxSecretSize = 4096

// Config is the content of the configuration file.
type Config struct {
	Push     Push      `toml:"push"`
	JMAP     *JMAP     `toml:"jmap"`
	Accounts []Account `toml:"account"`
}

// JMAP configures the JMAP server, which serves every account that has an
// [account.jmap] section. It is nil when the file has no [jmap] section.
type JMAP struct {
	// Listen is the address to listen on, as host:port, for plain HTTP. A
	// reverse proxy that serves TLS goes in front: JMAP clients refuse a
	// server without TLS.
	Listen string `toml:"listen"`

	// PublicURL is how clients reach the server through that proxy, as an
	// https:// address.
	PublicURL string `toml:"public_url"`

	// Index is the index file. It is made if it does not exist, and can be
	// deleted at any time to be built again from the mailbox.
	Index string `toml:"index"`

	// IndexKeyFile and IndexKeyEnv say where the key that encrypts the
	// index is kept: a file holding it alone on one line, or an environment
	// variable. Exactly one of them must be set.
	IndexKeyFile string `toml:"index_key_file"`
	IndexKeyEnv  string `toml:"index_key_env"`

	// AllowPlaintextPush lets a client subscribe to push without giving
	// encryption keys, and get its push messages unencrypted. Off, such a
	// subscription is refused. The messages say only that something
	// changed, but the push servers they pass through can read them.
	AllowPlaintextPush bool `toml:"allow_plaintext_push"`
}

// AccountJMAP configures JMAP for an account.
type AccountJMAP struct {
	// Enabled switches the mode off when false. A section without it
	// counts as switched on.
	Enabled *bool `toml:"enabled"`

	// Name is the name shown with the account's addresses, as the sender
	// of its mail. It may be left out.
	Name string `toml:"name"`

	// Addresses lists the addresses mail may be sent from, each of which
	// becomes an identity. An entry of "*", "@" and a domain allows any
	// address in that domain. It defaults to the username, when that is an
	// address. Only the mail provider knows which addresses it accepts;
	// list those it does.
	Addresses []string `toml:"addresses"`
}

// JMAPEnabled reports whether the account is served over JMAP.
func (a Account) JMAPEnabled() bool {
	return a.JMAP != nil && (a.JMAP.Enabled == nil || *a.JMAP.Enabled)
}

// IndexKey returns the index key as it is written, reading it from its
// source on every call. Errors never contain any part of it.
func (j JMAP) IndexKey() (string, error) {
	return readSecret(j.IndexKeyFile, j.IndexKeyEnv)
}

// Push holds what all outgoing push messages have in common.
type Push struct {
	// AllowedHosts lists the hosts Kittiwake may post push messages to, as
	// a name or address with an optional port. Anything else is refused, so
	// with nothing listed no push message leaves at all.
	AllowedHosts []string `toml:"allowed_hosts"`
}

// Account describes one mailbox to watch.
type Account struct {
	// Name labels the account in logs. It is chosen by the operator and is
	// never sent to the mail server.
	Name string `toml:"name"`

	// IMAP is the mail server as host:port. The connection uses TLS from the
	// first byte, which is normally port 993.
	IMAP string `toml:"imap"`

	// SMTP is the provider's submission server as host:port, through which
	// JMAP apps send. Port 465 starts with TLS and any other port must offer
	// STARTTLS, unless SMTPTLS says otherwise. It may be left out, and then
	// the account cannot send. It logs in with the same username and
	// password as IMAP.
	SMTP string `toml:"smtp"`

	// SMTPTLS is "implicit" to start with TLS, or "starttls" to ask for
	// STARTTLS, whatever the port. It is only needed for an unusual port.
	SMTPTLS string `toml:"smtp_tls"`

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

	// Wake configures wake signals. It is nil when the account has no
	// [account.wake] section.
	Wake *Wake `toml:"wake"`

	// Notify configures notifications. It is nil when the account has no
	// [account.notify] section.
	Notify *Notify `toml:"notify"`

	// JMAP serves the account over JMAP. It is nil when the account has no
	// [account.jmap] section.
	JMAP *AccountJMAP `toml:"jmap"`
}

// Wake configures wake signals for an account: a push with no content, sent
// to an address a mail app has handed out, that makes the app check for
// mail.
type Wake struct {
	// Enabled switches the mode off when false. A section without it
	// counts as switched on.
	Enabled *bool `toml:"enabled"`

	// URLFile and URLEnv say where the address is kept: a file holding it
	// alone on one line, or an environment variable. Exactly one of them
	// must be set. The address is a secret, because anyone who has it can
	// make the app check for mail.
	URLFile string `toml:"url_file"`
	URLEnv  string `toml:"url_env"`
}

// WakeEnabled reports whether wake signals are switched on for the account.
func (a Account) WakeEnabled() bool {
	return a.Wake != nil && (a.Wake.Enabled == nil || *a.Wake.Enabled)
}

// Notify configures notifications for an account: a message about new mail,
// published to a topic on an ntfy server for the ntfy app to show.
type Notify struct {
	// Enabled switches the mode off when false. A section without it
	// counts as switched on.
	Enabled *bool `toml:"enabled"`

	// URLFile and URLEnv say where the address of the topic is kept: a file
	// holding it alone on one line, or an environment variable. Exactly one
	// of them must be set. The address is kept like a secret, because on a
	// server that lets anyone subscribe, whoever has it can read the
	// notifications.
	URLFile string `toml:"url_file"`
	URLEnv  string `toml:"url_env"`

	// TokenFile and TokenEnv say where the access token for the server is
	// kept, in the same way. At most one of them may be set, and neither
	// for a server that asks for no token.
	TokenFile string `toml:"token_file"`
	TokenEnv  string `toml:"token_env"`

	// Content says how much of a message a notification shows: "none",
	// "sender" or "sender+subject". It defaults to "none", so that nothing
	// of a message leaves the mailbox unless that is asked for.
	Content string `toml:"content"`
}

// NotifyEnabled reports whether notifications are switched on for the
// account.
func (a Account) NotifyEnabled() bool {
	return a.Notify != nil && (a.Notify.Enabled == nil || *a.Notify.Enabled)
}

var (
	accountNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	envNameRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Load reads and checks the configuration file at path. A relative path to
// a secret is taken from the directory the configuration file is in, so that
// they can be moved together and do not depend on where the program was
// started.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	beside := func(file *string) {
		if *file != "" && !filepath.IsAbs(*file) {
			*file = filepath.Join(filepath.Dir(path), *file)
		}
	}
	for i := range cfg.Accounts {
		acct := &cfg.Accounts[i]
		beside(&acct.PasswordFile)
		if acct.Wake != nil {
			beside(&acct.Wake.URLFile)
		}
		if acct.Notify != nil {
			beside(&acct.Notify.URLFile)
			beside(&acct.Notify.TokenFile)
		}
	}
	if cfg.JMAP != nil {
		beside(&cfg.JMAP.Index)
		beside(&cfg.JMAP.IndexKeyFile)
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
	jmapAccounts := 0
	for _, a := range c.Accounts {
		if a.JMAPEnabled() {
			jmapAccounts++
		}
	}
	switch {
	case c.JMAP != nil:
		for _, err := range c.JMAP.check() {
			errs = append(errs, fmt.Errorf("jmap: %w", err))
		}
	case jmapAccounts > 0:
		errs = append(errs, errors.New("an account has [account.jmap] but there is no [jmap] section saying where to listen"))
	}
	for _, host := range c.Push.AllowedHosts {
		if _, err := push.ParseHost(host); err != nil {
			errs = append(errs, fmt.Errorf("push: allowed_hosts: %w", err))
		}
	}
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

	if a.SMTP != "" {
		if err := checkHostPort(a.SMTP); err != nil {
			errs = append(errs, fmt.Errorf("smtp: %w", err))
		}
	}
	switch {
	case a.SMTPTLS == "":
	case a.SMTP == "":
		errs = append(errs, errors.New("smtp_tls is set but smtp is not"))
	case a.SMTPTLS != "implicit" && a.SMTPTLS != "starttls":
		errs = append(errs, fmt.Errorf("smtp_tls must be \"implicit\" or \"starttls\", not %q", a.SMTPTLS))
	}

	switch {
	case a.Username == "":
		errs = append(errs, errors.New("username is required"))
	case hasControlChar(a.Username):
		errs = append(errs, errors.New("username contains a control character"))
	}

	if err := checkSecretSource("password", a.PasswordFile, a.PasswordEnv); err != nil {
		errs = append(errs, err)
	}
	if a.WakeEnabled() {
		if err := checkSecretSource("url", a.Wake.URLFile, a.Wake.URLEnv); err != nil {
			errs = append(errs, fmt.Errorf("wake: %w", err))
		}
	}
	if a.NotifyEnabled() {
		for _, err := range a.Notify.check() {
			errs = append(errs, fmt.Errorf("notify: %w", err))
		}
	}

	if a.JMAPEnabled() {
		for _, err := range a.JMAP.check(a.Username) {
			errs = append(errs, fmt.Errorf("jmap: %w", err))
		}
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

// check validates an account's JMAP settings and fills in the addresses
// when none are given.
func (j *AccountJMAP) check(username string) []error {
	var errs []error
	if hasControlChar(j.Name) {
		errs = append(errs, errors.New("name contains a control character"))
	}
	if j.Addresses == nil && strings.Contains(username, "@") {
		j.Addresses = []string{username}
	}
	seen := map[string]bool{}
	for _, addr := range j.Addresses {
		key := strings.ToLower(addr)
		switch {
		case !validAddress(addr):
			errs = append(errs, fmt.Errorf("addresses: %q is not an address", addr))
		case seen[key]:
			errs = append(errs, fmt.Errorf("addresses: %q is listed more than once", addr))
		}
		seen[key] = true
	}
	return errs
}

// validAddress reports whether s looks like an address, or like "*@" and a
// domain: a local part, "@" and a domain, without spaces, controls or angle
// brackets.
func validAddress(s string) bool {
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || len(s) > 254 || hasControlChar(s) {
		return false
	}
	return !strings.ContainsAny(s, " <>") && !strings.Contains(s[at+1:], "*")
}

// check validates the JMAP server's settings.
func (j *JMAP) check() []error {
	var errs []error
	if j.Listen == "" {
		errs = append(errs, errors.New("listen is required, as host:port"))
	} else if host, port, err := net.SplitHostPort(j.Listen); err != nil {
		errs = append(errs, fmt.Errorf("listen: %q is not host:port", j.Listen))
	} else if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		errs = append(errs, fmt.Errorf("listen: %q has no valid port", j.Listen))
	} else if hasControlChar(host) {
		errs = append(errs, errors.New("listen contains a control character"))
	}
	if u, err := url.Parse(j.PublicURL); j.PublicURL == "" || err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		errs = append(errs, errors.New("public_url is required: the https:// address clients reach the server at, through the reverse proxy"))
	}
	if j.Index == "" {
		errs = append(errs, errors.New("index is required: the file the index of the mailbox is kept in"))
	}
	if err := checkSecretSource("index_key", j.IndexKeyFile, j.IndexKeyEnv); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// check validates the settings for notifications and fills in defaults.
func (n *Notify) check() []error {
	var errs []error
	if err := checkSecretSource("url", n.URLFile, n.URLEnv); err != nil {
		errs = append(errs, err)
	}
	// The token is the one secret that may be left out.
	if n.TokenFile != "" || n.TokenEnv != "" {
		if err := checkSecretSource("token", n.TokenFile, n.TokenEnv); err != nil {
			errs = append(errs, err)
		}
	}
	if n.Content == "" {
		n.Content = notify.ContentNone.String()
	}
	if _, err := notify.ParseContent(n.Content); err != nil {
		errs = append(errs, fmt.Errorf("content: %w", err))
	}
	return errs
}

// checkSecretSource checks the pair of settings that say where a secret is
// kept, named <name>_file and <name>_env.
func checkSecretSource(name, file, env string) error {
	switch {
	case file == "" && env == "":
		return fmt.Errorf("one of %s_file or %s_env is required", name, name)
	case file != "" && env != "":
		return fmt.Errorf("set only one of %s_file and %s_env", name, name)
	case env != "" && !envNameRE.MatchString(env):
		return fmt.Errorf("%s_env is not a valid environment variable name", name)
	}
	return nil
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
	return readSecret(a.PasswordFile, a.PasswordEnv)
}

// Address returns the address wake signals are posted to, reading it from
// its source on every call like a password. It is a secret too, and errors
// never contain any part of it.
func (w Wake) Address() (string, error) {
	return readSecret(w.URLFile, w.URLEnv)
}

// Address returns the address of the topic notifications are published to,
// reading it from its source on every call like a password. Errors never
// contain any part of it.
func (n Notify) Address() (string, error) {
	return readSecret(n.URLFile, n.URLEnv)
}

// HasToken reports whether an access token is configured.
func (n Notify) HasToken() bool {
	return n.TokenFile != "" || n.TokenEnv != ""
}

// Token returns the access token for the push server, reading it from its
// source on every call like a password. Errors never contain any part of
// it.
func (n Notify) Token() (string, error) {
	return readSecret(n.TokenFile, n.TokenEnv)
}

// Level returns how much of a message a notification shows.
func (n Notify) Level() notify.Content {
	level, _ := notify.ParseContent(n.Content) // checked when the file was read
	return level
}

// readSecret reads a secret from an environment variable if one is named,
// and from a file otherwise.
func readSecret(file, env string) (string, error) {
	if env != "" {
		value := os.Getenv(env)
		if value == "" {
			return "", fmt.Errorf("environment variable %s is not set", env)
		}
		return value, nil
	}
	return readSecretFile(file)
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
	if c.JMAP != nil {
		served := false
		for _, acct := range c.Accounts {
			served = served || acct.JMAPEnabled()
		}
		if served && len(c.Push.AllowedHosts) == 0 {
			warnings = append(warnings,
				"jmap: [push] allowed_hosts is empty, so apps cannot subscribe to push; add the push server the apps use")
		}
		if c.JMAP.AllowPlaintextPush {
			warnings = append(warnings,
				"jmap: allow_plaintext_push is on, so push messages to apps that give no keys are sent unencrypted")
		}
	}
	for _, acct := range c.Accounts {
		switch {
		case acct.JMAPEnabled() && acct.SMTP == "":
			warnings = append(warnings, fmt.Sprintf("account %q: smtp is not set, so JMAP apps cannot send from it", acct.Name))
		case !acct.JMAPEnabled() && acct.SMTP != "":
			warnings = append(warnings, fmt.Sprintf("account %q: smtp is only used in JMAP mode, which is off", acct.Name))
		}
	}
	if runtime.GOOS == "windows" {
		return warnings // file modes there say nothing about who can read a file
	}
	if c.JMAP != nil && c.JMAP.IndexKeyFile != "" {
		if info, err := os.Stat(c.JMAP.IndexKeyFile); err == nil && info.Mode().Perm()&0o004 != 0 {
			warnings = append(warnings, fmt.Sprintf(
				"jmap: %s can be read by every user on this machine (mode %04o); chmod 600 is safer",
				c.JMAP.IndexKeyFile, info.Mode().Perm()))
		}
	}
	for _, acct := range c.Accounts {
		files := []string{acct.PasswordFile}
		if acct.WakeEnabled() {
			files = append(files, acct.Wake.URLFile)
		}
		if acct.NotifyEnabled() {
			files = append(files, acct.Notify.URLFile, acct.Notify.TokenFile)
		}
		for _, file := range files {
			if file == "" {
				continue
			}
			info, err := os.Stat(file)
			if err != nil {
				continue // reading the secret reports files that cannot be read
			}
			if info.Mode().Perm()&0o004 != 0 {
				warnings = append(warnings, fmt.Sprintf(
					"account %q: %s can be read by every user on this machine (mode %04o); chmod 600 is safer",
					acct.Name, file, info.Mode().Perm()))
			}
		}
	}
	return warnings
}
