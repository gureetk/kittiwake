// Package smtpsend hands messages to the mail provider's submission server
// over SMTP, logged in as the mailbox.
//
// The connection is protected before anything about the mailbox is sent:
// TLS from the first byte on port 465, and STARTTLS, which the server must
// offer, on any other port. Every exchange has a time limit, the password
// is read again before every login, and after a refused login no login is
// tried again for a while, so that a wrong password cannot lock the account.
//
// Errors say which step failed and with which reply code. The server's own
// wording, which can repeat an address, is kept apart from the error's text
// so that it never reaches a log by accident.
package smtpsend

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultDialTimeout    = 30 * time.Second
	defaultCommandTimeout = 30 * time.Second

	// RFC 5321 (4.5.3.2.6) asks a client to wait ten minutes for the reply
	// to the end of a message, which a server may take to check it.
	defaultDataTimeout = 10 * time.Minute

	// After a refused login, no login is tried for this long, doubling
	// with each further refusal.
	loginBackoffMin = time.Minute
	loginBackoffMax = 30 * time.Minute

	// maxAddress is the longest address SMTP carries (RFC 5321, 4.5.3.1.3,
	// less the angle brackets).
	maxAddress = 254

	// chunk is how much of a message is written under one time limit, so
	// that a large message on a slow line is not cut off while it is still
	// moving.
	chunk = 32 << 10
)

// Options says how to reach the submission server.
type Options struct {
	// Account labels the account in logs.
	Account string

	// Addr is the server as host:port.
	Addr string

	// TLS says how the connection is protected. By default port 465 starts
	// with TLS and any other port must offer STARTTLS; nothing is sent
	// without one or the other.
	TLS TLSMode

	// Username and Password log in. Password is called before every login.
	Username string
	Password func() (string, error)

	// LocalName is the name given in EHLO. It defaults to "localhost",
	// which submission servers accept from a logged-in client.
	LocalName string

	Logger *slog.Logger

	// TLSConfig replaces the default TLS settings. It exists for tests,
	// which have to trust a throwaway certificate.
	TLSConfig *tls.Config

	// Time limits: for connecting and the TLS handshake, for each exchange,
	// and for the reply to the end of a message. Zero means the default.
	DialTimeout, CommandTimeout, DataTimeout time.Duration
}

// TLSMode says how a connection is protected.
type TLSMode int

const (
	// TLSByPort starts with TLS on port 465 and uses STARTTLS elsewhere.
	TLSByPort TLSMode = iota
	// TLSImplicit starts with TLS whatever the port.
	TLSImplicit
	// TLSStartTLS asks for STARTTLS whatever the port.
	TLSStartTLS
)

// Sender sends messages for one account. It is safe for concurrent use;
// each message gets a connection of its own.
type Sender struct {
	opts     Options
	host     string
	implicit bool
	log      *slog.Logger

	mu        sync.Mutex
	refusals  int
	quietTill time.Time
	refused   error
}

// New checks the options and returns a Sender. It does not connect.
func New(opts Options) (*Sender, error) {
	host, port, err := net.SplitHostPort(opts.Addr)
	if err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("address %q is not host:port", opts.Addr)
	}
	if opts.Password == nil {
		return nil, errors.New("no password source")
	}
	if opts.LocalName == "" {
		opts.LocalName = "localhost"
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = defaultDialTimeout
	}
	if opts.CommandTimeout <= 0 {
		opts.CommandTimeout = defaultCommandTimeout
	}
	if opts.DataTimeout <= 0 {
		opts.DataTimeout = defaultDataTimeout
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	implicit := port == "465"
	switch opts.TLS {
	case TLSImplicit:
		implicit = true
	case TLSStartTLS:
		implicit = false
	}
	return &Sender{
		opts: opts, host: host, implicit: implicit,
		log: log.With("account", opts.Account),
	}, nil
}

// Envelope is who a message is from and to, as SMTP carries it: the return
// address and the recipients, which need not match the message's header.
type Envelope struct {
	From string
	To   []string
}

// Sent is the server's answer to a message it took.
type Sent struct {
	// Reply is the server's final reply, such as "250 2.0.0 Ok: queued".
	// It is the server's wording and is not for logs.
	Reply string
}

// Step names the part of a conversation with the server that failed.
type Step string

const (
	StepConnect Step = "connecting"
	StepLogin   Step = "logging in"
	StepFrom    Step = "giving the sender"
	StepTo      Step = "giving a recipient"
	StepData    Step = "sending the message"
)

// Kind sorts failures by what the caller can do about them.
type Kind int

const (
	// Unreachable: the server could not be reached or the connection broke
	// before the message was handed over. Nothing was sent.
	Unreachable Kind = iota + 1

	// Temporary: the server refused for now, with a 4xx reply. Nothing was
	// sent; trying later may work.
	Temporary

	// Refused: the server refused for good, with a 5xx reply. Nothing was
	// sent.
	Refused

	// LoginRefused: the server did not accept the login, or a recent
	// refusal means none is tried yet. Nothing was sent.
	LoginRefused

	// TooLarge: the message is larger than the server takes. Nothing was
	// sent. Error.MaxSize holds the server's limit when it gave one.
	TooLarge

	// Unsupported: the server lacks something the message needs, such as
	// SMTPUTF8 for an address outside ASCII, or the connection could not be
	// protected. Nothing was sent.
	Unsupported

	// Uncertain: the whole message was handed over, but the server's reply
	// to it did not arrive. It may have been sent. It must not be sent
	// again without asking.
	Uncertain
)

func (k Kind) String() string {
	switch k {
	case Unreachable:
		return "unreachable"
	case Temporary:
		return "temporary"
	case Refused:
		return "refused"
	case LoginRefused:
		return "login refused"
	case TooLarge:
		return "too large"
	case Unsupported:
		return "unsupported"
	case Uncertain:
		return "uncertain"
	}
	return "unknown"
}

// Error is a failure to send. Its text names the step and the reply code,
// never the server's wording or an address.
type Error struct {
	Kind Kind
	Step Step

	// Code is the server's reply code, or zero when there was none.
	Code int

	// Recipients lists the recipients the server refused, for StepTo.
	Recipients []string

	// MaxSize is the server's size limit, for TooLarge, or zero.
	MaxSize int64

	// ServerText is the server's own wording, for showing to the person
	// who sent the message. It can repeat addresses and is not for logs.
	ServerText string

	// Err is the cause, when the failure was not a reply from the server.
	Err error
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Step.String())
	b.WriteString(": ")
	switch {
	case e.Code != 0:
		fmt.Fprintf(&b, "the server replied %d", e.Code)
		if e.Step == StepTo && len(e.Recipients) > 0 {
			fmt.Fprintf(&b, " for %d recipient(s)", len(e.Recipients))
		}
	case e.Err != nil:
		b.WriteString(e.Err.Error())
	default:
		b.WriteString(e.Kind.String())
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

func (s Step) String() string { return string(s) }

// Send hands a message to the server. msg is the message as it is to be
// delivered, header and body, with any Bcc field already taken out.
//
// Every recipient must be accepted for the message to be sent: when the
// server refuses one, the transaction is abandoned and the error lists
// every refusal, so that the sender can correct the list and try again.
func (s *Sender) Send(ctx context.Context, env Envelope, msg []byte) (*Sent, error) {
	utf8Needed, err := checkEnvelope(env)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if time.Now().Before(s.quietTill) {
		err := s.refused
		s.mu.Unlock()
		return nil, &Error{Kind: LoginRefused, Step: StepLogin, Err: fmt.Errorf("not logging in again yet after a refusal: %w", err)}
	}
	s.mu.Unlock()

	password, err := s.opts.Password()
	if err != nil {
		return nil, &Error{Kind: Unsupported, Step: StepLogin, Err: fmt.Errorf("reading the password: %w", err)}
	}

	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer c.close()

	if err := c.login(s.opts.Username, password); err != nil {
		var se *Error
		if errors.As(err, &se) && se.Kind == LoginRefused {
			s.refusal(err)
			if se.ServerText != "" {
				s.log.Debug("server response", "text", se.ServerText)
			}
		}
		return nil, err
	}
	// A login that worked ends the pause as well as the count; see the
	// same in imapread.
	s.mu.Lock()
	s.refusals, s.refused, s.quietTill = 0, nil, time.Time{}
	s.mu.Unlock()

	sent, err := c.transaction(env, Canonical(msg), utf8Needed)
	if err != nil {
		return nil, err
	}
	c.quit()
	return sent, nil
}

// Canonical returns msg with every line ending as CRLF: a carriage return
// or a line feed on its own becomes the pair. A message that needs no
// change, which is the usual case, is returned as it is, without a copy.
//
// Send does this to what it sends. Whoever reads a message's header to
// decide about sending it, or takes fields out of it first, has to do it
// before that, or it reads other lines than the ones that go out.
//
// SMTP forbids a client to send either on its own (RFC 5321, 2.3.8), and
// with reason: servers have differed on whether one ends a line, and so
// on where a message ends, which lets a message carry a second one past
// the server it was handed to. A message being forwarded goes out as it
// came in, so what is in it is not the sender's to vouch for.
func Canonical(msg []byte) []byte {
	lone := 0
	for i, c := range msg {
		switch {
		case c == '\r' && (i+1 == len(msg) || msg[i+1] != '\n'):
			lone++
		case c == '\n' && (i == 0 || msg[i-1] != '\r'):
			lone++
		}
	}
	if lone == 0 {
		return msg
	}
	out := make([]byte, 0, len(msg)+lone)
	for i, c := range msg {
		switch {
		case c == '\r' && (i+1 == len(msg) || msg[i+1] != '\n'):
			out = append(out, '\r', '\n')
		case c == '\n' && (i == 0 || msg[i-1] != '\r'):
			out = append(out, '\r', '\n')
		default:
			out = append(out, c)
		}
	}
	return out
}

// refusal notes a refused login and works out how long to wait before the
// next one.
func (s *Sender) refusal(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wait := loginBackoffMin
	for i := 0; i < s.refusals && wait < loginBackoffMax; i++ {
		wait *= 2
	}
	wait = min(wait, loginBackoffMax)
	s.refusals++
	s.quietTill = time.Now().Add(wait)
	s.refused = err
	s.log.Warn("the mail server refused the login for sending; check the password", "retry_after", wait.String())
}

// checkEnvelope refuses addresses that SMTP cannot carry, or that would
// smuggle a command in, and reports whether any of them needs SMTPUTF8.
func checkEnvelope(env Envelope) (bool, error) {
	utf8Needed := false
	check := func(addr string, empty bool) error {
		if addr == "" && empty {
			return nil
		}
		if !validAddress(addr) {
			return errors.New("not an address SMTP can carry")
		}
		if !isASCII(addr) {
			utf8Needed = true
		}
		return nil
	}
	if err := check(env.From, true); err != nil {
		return false, &Error{Kind: Refused, Step: StepFrom, Err: err}
	}
	if len(env.To) == 0 {
		return false, &Error{Kind: Refused, Step: StepTo, Err: errors.New("no recipients")}
	}
	var bad []string
	for _, to := range env.To {
		if check(to, false) != nil {
			bad = append(bad, to)
		}
	}
	if len(bad) > 0 {
		return false, &Error{Kind: Refused, Step: StepTo, Recipients: bad, Err: errors.New("not an address SMTP can carry")}
	}
	return utf8Needed, nil
}

// validAddress reports whether addr can go between the angle brackets of
// MAIL FROM or RCPT TO: a local part, "@" and a domain, valid UTF-8,
// without spaces, controls or brackets. The server checks the rest.
func validAddress(addr string) bool {
	if len(addr) > maxAddress || !utf8.ValidString(addr) {
		return false
	}
	at := strings.LastIndexByte(addr, '@')
	if at <= 0 || at == len(addr)-1 {
		return false
	}
	for _, r := range addr {
		if r <= ' ' || r == 0x7f || r == '<' || r == '>' || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// header returns the header of msg, whose line endings are CRLF: all of it
// up to the first empty line.
func header(msg []byte) []byte {
	if bytes.HasPrefix(msg, []byte("\r\n")) {
		return nil
	}
	if i := bytes.Index(msg, []byte("\r\n\r\n")); i >= 0 {
		return msg[:i]
	}
	return msg
}

func has8bit(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return true
		}
	}
	return false
}

// conn is one conversation with the server.
type conn struct {
	s      *Sender
	raw    net.Conn // every deadline is set here; TLS passes it on
	client *smtp.Client
	stop   func() bool

	mu        sync.Mutex
	cancelled bool // the request went away; every wait ends at once
}

// dial connects, protects the connection and reads the server's
// extensions.
func (s *Sender) dial(ctx context.Context) (*conn, error) {
	cfg := &tls.Config{}
	if s.opts.TLSConfig != nil {
		cfg = s.opts.TLSConfig.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = s.host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}

	dialCtx, cancel := context.WithTimeout(ctx, s.opts.DialTimeout)
	defer cancel()
	var d net.Dialer
	raw, err := d.DialContext(dialCtx, "tcp", s.opts.Addr)
	if err != nil {
		return nil, &Error{Kind: Unreachable, Step: StepConnect, Err: cutDown(err)}
	}
	c := &conn{s: s, raw: raw}
	c.watch(ctx)

	nc := raw
	if s.implicit {
		tc := tls.Client(raw, cfg)
		if err := tc.HandshakeContext(dialCtx); err != nil {
			c.close()
			var notTLS tls.RecordHeaderError
			if errors.As(err, &notTLS) {
				return nil, &Error{Kind: Unsupported, Step: StepConnect, Err: errors.New("the server did not answer with TLS on port 465")}
			}
			return nil, tlsError(err)
		}
		nc = tc
	}

	c.deadline(s.opts.CommandTimeout)
	client, err := smtp.NewClient(nc, s.host)
	if err != nil {
		c.close()
		return nil, replyError(StepConnect, err)
	}
	c.client = client
	if err := c.do(func() error { return client.Hello(s.opts.LocalName) }); err != nil {
		c.close()
		return nil, replyError(StepConnect, err)
	}
	if !s.implicit {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			c.close()
			return nil, &Error{Kind: Unsupported, Step: StepConnect, Err: errors.New("the server does not offer STARTTLS, and nothing is sent without it; port 465 starts with TLS")}
		}
		if err := c.do(func() error { return client.StartTLS(cfg) }); err != nil {
			c.close()
			var tp *textproto.Error
			if errors.As(err, &tp) {
				return nil, replyError(StepConnect, err)
			}
			return nil, tlsError(err)
		}
	}
	return c, nil
}

// watch makes a cancelled request break off whatever the connection is
// waiting for, and every wait after it.
func (c *conn) watch(ctx context.Context) {
	c.stop = context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.cancelled = true
		c.raw.SetDeadline(time.Unix(1, 0))
	})
}

// tlsError sorts a failed TLS handshake: a certificate that does not check
// out will not fix itself, anything else may.
func tlsError(err error) error {
	var cv *tls.CertificateVerificationError
	if errors.As(err, &cv) {
		return &Error{Kind: Unsupported, Step: StepConnect, Err: errors.New("the server's certificate could not be verified")}
	}
	return &Error{Kind: Unreachable, Step: StepConnect, Err: fmt.Errorf("TLS handshake: %w", cutDown(err))}
}

// deadline gives the next exchange d to finish, unless the request has
// gone away.
func (c *conn) deadline(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cancelled {
		c.raw.SetDeadline(time.Now().Add(d))
	}
}

// do runs one exchange within the command time limit.
func (c *conn) do(f func() error) error {
	c.deadline(c.s.opts.CommandTimeout)
	return f()
}

func (c *conn) close() {
	c.stop()
	if c.client != nil {
		c.client.Close()
	} else {
		c.raw.Close()
	}
}

// quit ends the conversation politely. Nothing depends on it.
func (c *conn) quit() {
	c.deadline(5 * time.Second)
	c.client.Quit()
}

// login authenticates with PLAIN where offered and LOGIN otherwise.
func (c *conn) login(username, password string) error {
	ok, mechs := c.client.Extension("AUTH")
	if !ok {
		return &Error{Kind: Unsupported, Step: StepLogin, Err: errors.New("the server offers no login")}
	}
	var auth smtp.Auth
	switch list := strings.Fields(strings.ToUpper(mechs)); {
	case contains(list, "PLAIN"):
		auth = smtp.PlainAuth("", username, password, c.s.host)
	case contains(list, "LOGIN"):
		auth = &loginAuth{username: username, password: password}
	default:
		return &Error{Kind: Unsupported, Step: StepLogin, Err: errors.New("the server offers no way to log in that Kittiwake supports (PLAIN or LOGIN)")}
	}
	if err := c.do(func() error { return c.client.Auth(auth) }); err != nil {
		var tp *textproto.Error
		if errors.As(err, &tp) && tp.Code >= 500 {
			// 535 and its kin: the password is wrong or not allowed here.
			return &Error{Kind: LoginRefused, Step: StepLogin, Code: tp.Code, ServerText: tp.Msg}
		}
		return replyError(StepLogin, err)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// transaction sends MAIL, RCPT and DATA, keeping the server's replies.
func (c *conn) transaction(env Envelope, msg []byte, utf8Needed bool) (*Sent, error) {
	var params []string
	if ok, limit := c.client.Extension("SIZE"); ok {
		if max, err := strconv.ParseInt(strings.TrimSpace(limit), 10, 64); err == nil && max > 0 && int64(len(msg)) > max {
			return nil, &Error{Kind: TooLarge, Step: StepFrom, MaxSize: max}
		}
		params = append(params, "SIZE="+strconv.Itoa(len(msg)))
	}
	if ok, _ := c.client.Extension("8BITMIME"); ok && has8bit(msg) {
		params = append(params, "BODY=8BITMIME")
	}
	// An address outside ASCII cannot go without SMTPUTF8. A header field
	// outside ASCII should not (RFC 6531, 3.4), since 8BITMIME speaks of
	// the body alone; but servers that do not offer it have long taken
	// such messages, and refusing to send one would help nobody.
	offered, _ := c.client.Extension("SMTPUTF8")
	switch {
	case utf8Needed && !offered:
		return nil, &Error{Kind: Unsupported, Step: StepFrom, Err: errors.New("an address is outside ASCII and the server does not offer SMTPUTF8")}
	case utf8Needed, offered && has8bit(header(msg)):
		params = append(params, "SMTPUTF8")
	}

	line := "MAIL FROM:<" + env.From + ">"
	if len(params) > 0 {
		line += " " + strings.Join(params, " ")
	}
	if _, _, err := c.cmd(StepFrom, 250, "%s", line); err != nil {
		var se *Error
		if errors.As(err, &se) && se.Code == 552 {
			se.Kind = TooLarge
		}
		return nil, err
	}

	var refused []string
	var first *Error
	for _, to := range env.To {
		_, _, err := c.cmd(StepTo, 25, "RCPT TO:<%s>", to)
		if err == nil {
			continue
		}
		var se *Error
		if !errors.As(err, &se) || se.Code == 0 {
			return nil, err // the connection broke
		}
		if first == nil || (first.Kind == Temporary && se.Kind == Refused) {
			first = se
		}
		refused = append(refused, to)
	}
	if first != nil {
		c.cmd(StepTo, 250, "RSET")
		first.Recipients = refused
		return nil, first
	}

	if _, _, err := c.cmd(StepData, 354, "DATA"); err != nil {
		return nil, err
	}
	// The dot writer doubles leading dots and ends the message with a line
	// of its own. Line endings are CRLF already; see canonical.
	w := c.client.Text.DotWriter()
	for rest := msg; len(rest) > 0; {
		n := min(len(rest), chunk)
		c.deadline(c.s.opts.CommandTimeout)
		if _, err := w.Write(rest[:n]); err != nil {
			return nil, &Error{Kind: Unreachable, Step: StepData, Err: cutDown(err)}
		}
		rest = rest[n:]
	}
	c.deadline(c.s.opts.CommandTimeout)
	if err := w.Close(); err != nil {
		// The final dot may or may not have reached the server.
		return nil, &Error{Kind: Uncertain, Step: StepData, Err: cutDown(err)}
	}
	c.deadline(c.s.opts.DataTimeout)
	code, text, err := c.client.Text.ReadResponse(250)
	if err != nil {
		var tp *textproto.Error
		if errors.As(err, &tp) {
			se := replyError(StepData, err).(*Error)
			if tp.Code == 552 {
				se.Kind = TooLarge
			}
			return nil, se
		}
		return nil, &Error{Kind: Uncertain, Step: StepData, Err: cutDown(err)}
	}
	return &Sent{Reply: strconv.Itoa(code) + " " + flatten(text)}, nil
}

// cmd sends one command and reads its reply, which must start with expect.
func (c *conn) cmd(step Step, expect int, format string, args ...any) (int, string, error) {
	c.deadline(c.s.opts.CommandTimeout)
	text := c.client.Text
	id, err := text.Cmd(format, args...)
	if err != nil {
		return 0, "", &Error{Kind: Unreachable, Step: step, Err: cutDown(err)}
	}
	text.StartResponse(id)
	defer text.EndResponse(id)
	code, msg, err := text.ReadResponse(expect)
	if err != nil {
		return code, msg, replyError(step, err)
	}
	return code, msg, nil
}

// replyError sorts an error from an exchange: a reply from the server by
// its code, anything else as a broken connection.
func replyError(step Step, err error) error {
	var tp *textproto.Error
	if errors.As(err, &tp) {
		e := &Error{Kind: Refused, Step: step, Code: tp.Code, ServerText: flatten(tp.Msg)}
		if tp.Code >= 400 && tp.Code < 500 {
			e.Kind = Temporary
		}
		return e
	}
	var se *Error
	if errors.As(err, &se) {
		return se
	}
	return &Error{Kind: Unreachable, Step: step, Err: cutDown(err)}
}

// flatten turns a multi-line reply into one line, as RFC 8621 asks for
// smtpReply.
func flatten(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// cutDown keeps the kind of a network error and drops what it says about
// addresses, which are those of the server and harmless, but long.
func cutDown(err error) error {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errors.New("no answer in time")
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err
	}
	return err
}

// loginAuth is the LOGIN mechanism, which net/smtp does not have and some
// servers offer alone. Like PlainAuth, it refuses to send anything over a
// connection without TLS.
type loginAuth struct {
	username, password string
	step               int
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("not logging in over a connection without TLS")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.username), nil
	case 2:
		return []byte(a.password), nil
	}
	return nil, errors.New("the server asked for more than a user name and password")
}
