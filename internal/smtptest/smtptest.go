// Package smtptest is an SMTP submission server for tests. It speaks just
// enough of RFC 5321 for Kittiwake's client: EHLO, STARTTLS, AUTH PLAIN and
// LOGIN, MAIL, RCPT, DATA, RSET, NOOP and QUIT. It keeps what it receives,
// and has switches to refuse, delay or break at each step.
//
// Nothing here ever talks to a real mail server.
package smtptest

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

// Options shape the server.
type Options struct {
	// Implicit starts every connection with TLS. Otherwise the server
	// offers STARTTLS, unless NoSTARTTLS.
	Implicit   bool
	NoSTARTTLS bool

	// Username and Password are the one login accepted.
	Username, Password string

	// Mechanisms lists the AUTH mechanisms offered, PLAIN and LOGIN by
	// default.
	Mechanisms []string

	// Size is advertised as the SIZE extension when above zero.
	Size int64

	// SMTPUTF8 and EightBitMIME advertise those extensions.
	SMTPUTF8, EightBitMIME bool
}

// Message is one message the server took.
type Message struct {
	From   string
	To     []string
	Params []string // the parameters given with MAIL FROM
	Data   []byte   // as received, with leading dots undone
}

// Server is a running test server.
type Server struct {
	// Addr is where it listens, as host:port.
	Addr string

	opts  Options
	ln    net.Listener
	creds *tls.Config
	roots *x509.CertPool
	cert  *x509.Certificate
	wg    sync.WaitGroup

	mu         sync.Mutex
	messages   []Message
	commands   []string
	greeting   int
	rejectFrom int
	rejectTo   map[string]int
	rejectData int
	dropData   bool
	holdData   chan struct{}
	releases   []func()
	logins     int
}

// New starts a server on the loopback interface. It stops when the test
// ends.
func New(tb testing.TB, opts Options) *Server {
	tb.Helper()
	if opts.Mechanisms == nil {
		opts.Mechanisms = []string{"PLAIN", "LOGIN"}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &Server{Addr: ln.Addr().String(), opts: opts, ln: ln, rejectTo: map[string]int{}}
	s.creds, s.roots = credentials(tb)
	s.cert = s.creds.Certificates[0].Leaf
	s.wg.Add(1)
	go s.serve()
	tb.Cleanup(func() {
		ln.Close()
		s.mu.Lock()
		releases := s.releases
		s.mu.Unlock()
		for _, release := range releases {
			release()
		}
		s.wg.Wait()
	})
	return s
}

// TLSConfig returns client settings that trust the server's certificate
// and nothing else.
func (s *Server) TLSConfig() *tls.Config { return &tls.Config{RootCAs: s.roots} }

// Certificate returns the server's certificate, for clients that have to
// trust it along with others.
func (s *Server) Certificate() *x509.Certificate { return s.cert }

// Messages returns the messages taken so far.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.messages...)
}

// Commands returns the commands received so far, in order, one verb each
// with its argument, credentials left out. "TLS" marks where a connection
// was protected and "CONNECT" where one began.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// Logins returns how many logins were tried.
func (s *Server) Logins() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins
}

// Greet makes the server greet with code, such as 554, instead of 220.
// Zero goes back to 220.
func (s *Server) Greet(code int) { s.set(func() { s.greeting = code }) }

// RejectFrom makes MAIL FROM fail with code. Zero accepts again.
func (s *Server) RejectFrom(code int) { s.set(func() { s.rejectFrom = code }) }

// RejectTo makes RCPT TO for addr fail with code. Zero accepts again.
func (s *Server) RejectTo(addr string, code int) {
	s.set(func() {
		if code == 0 {
			delete(s.rejectTo, addr)
		} else {
			s.rejectTo[addr] = code
		}
	})
}

// RejectData makes the reply to the end of a message code. Zero accepts
// again.
func (s *Server) RejectData(code int) { s.set(func() { s.rejectData = code }) }

// DropData makes the server close the connection once it has a message,
// without replying, and without keeping it.
func (s *Server) DropData(on bool) { s.set(func() { s.dropData = on }) }

// HoldData makes the server wait before replying to the end of a message
// until the returned function is called. The message is kept either way.
func (s *Server) HoldData() (release func()) {
	ch := make(chan struct{})
	var once sync.Once
	release = func() {
		once.Do(func() {
			s.mu.Lock()
			if s.holdData == ch {
				s.holdData = nil
			}
			s.mu.Unlock()
			close(ch)
		})
	}
	s.set(func() {
		s.holdData = ch
		s.releases = append(s.releases, release)
	})
	return release
}

func (s *Server) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *Server) note(cmd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, cmd)
}

func (s *Server) serve() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer c.Close()
			s.handle(c)
		}()
	}
}

// session is the state of one connection.
type session struct {
	s      *Server
	conn   net.Conn
	text   *textproto.Conn
	tls    bool
	authed bool
	from   *string
	params []string
	to     []string
}

func (s *Server) handle(c net.Conn) {
	s.note("CONNECT")
	if s.opts.Implicit {
		tc := tls.Server(c, s.creds)
		if tc.Handshake() != nil {
			return
		}
		s.note("TLS")
		c = tc
	}
	ss := &session{s: s, conn: c, text: textproto.NewConn(c), tls: s.opts.Implicit}
	c.SetDeadline(time.Now().Add(time.Minute))

	s.mu.Lock()
	greeting := s.greeting
	s.mu.Unlock()
	if greeting != 0 {
		ss.reply(greeting, "no service here")
		return
	}
	ss.reply(220, "smtptest ready")
	for {
		c.SetDeadline(time.Now().Add(time.Minute))
		line, err := ss.text.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		if verb == "AUTH" {
			mech, _, _ := strings.Cut(arg, " ")
			s.note("AUTH " + strings.ToUpper(mech))
		} else {
			s.note(strings.TrimSpace(verb + " " + arg))
		}
		if !ss.command(verb, arg) {
			return
		}
	}
}

func (ss *session) reply(code int, lines ...string) {
	for i, l := range lines {
		sep := " "
		if i < len(lines)-1 {
			sep = "-"
		}
		ss.text.PrintfLine("%d%s%s", code, sep, l)
	}
}

func (ss *session) reset() {
	ss.from, ss.params, ss.to = nil, nil, nil
}

// command carries out one command, and reports whether the connection
// goes on.
func (ss *session) command(verb, arg string) bool {
	s := ss.s
	switch verb {
	case "EHLO", "HELO":
		ss.reset()
		lines := []string{"smtptest"}
		if !ss.tls && !s.opts.Implicit && !s.opts.NoSTARTTLS {
			lines = append(lines, "STARTTLS")
		}
		if ss.tls {
			lines = append(lines, "AUTH "+strings.Join(s.opts.Mechanisms, " "))
		}
		if s.opts.Size > 0 {
			lines = append(lines, fmt.Sprintf("SIZE %d", s.opts.Size))
		}
		if s.opts.EightBitMIME {
			lines = append(lines, "8BITMIME")
		}
		if s.opts.SMTPUTF8 {
			lines = append(lines, "SMTPUTF8")
		}
		lines = append(lines, "ENHANCEDSTATUSCODES")
		ss.reply(250, lines...)
	case "STARTTLS":
		if ss.tls || s.opts.NoSTARTTLS {
			ss.reply(503, "5.5.1 not now")
			return true
		}
		ss.reply(220, "2.0.0 go ahead")
		tc := tls.Server(ss.conn, s.creds)
		if tc.Handshake() != nil {
			return false
		}
		s.note("TLS")
		ss.conn, ss.text, ss.tls = tc, textproto.NewConn(tc), true
		ss.authed = false
		ss.reset()
	case "AUTH":
		if !ss.tls {
			ss.reply(530, "5.7.0 TLS first")
			return true
		}
		if ss.authed {
			ss.reply(503, "5.5.1 already logged in")
			return true
		}
		user, pass, ok := ss.auth(arg)
		if !ok {
			return false
		}
		s.mu.Lock()
		s.logins++
		s.mu.Unlock()
		if user == "*" {
			ss.reply(501, "5.0.0 cancelled")
			return true
		}
		if user != s.opts.Username || pass != s.opts.Password {
			ss.reply(535, "5.7.8 authentication failed")
			return true
		}
		ss.authed = true
		ss.reply(235, "2.7.0 logged in")
	case "MAIL":
		if !ss.authed {
			ss.reply(530, "5.7.0 log in first")
			return true
		}
		addr, params, ok := path(arg, "FROM:")
		if !ok {
			ss.reply(501, "5.5.4 syntax")
			return true
		}
		s.mu.Lock()
		code := s.rejectFrom
		s.mu.Unlock()
		if code != 0 {
			ss.reply(code, fmt.Sprintf("<%s> not allowed", addr))
			return true
		}
		ss.from, ss.params, ss.to = &addr, params, nil
		ss.reply(250, "2.1.0 ok")
	case "RCPT":
		if ss.from == nil {
			ss.reply(503, "5.5.1 MAIL first")
			return true
		}
		addr, _, ok := path(arg, "TO:")
		if !ok {
			ss.reply(501, "5.5.4 syntax")
			return true
		}
		s.mu.Lock()
		code := s.rejectTo[addr]
		s.mu.Unlock()
		if code != 0 {
			ss.reply(code, fmt.Sprintf("<%s> recipient rejected", addr))
			return true
		}
		ss.to = append(ss.to, addr)
		ss.reply(250, "2.1.5 ok")
	case "DATA":
		if len(ss.to) == 0 {
			ss.reply(503, "5.5.1 RCPT first")
			return true
		}
		ss.reply(354, "go ahead")
		data, err := ss.text.ReadDotBytes()
		if err != nil {
			return false
		}
		s.mu.Lock()
		drop, code, hold := s.dropData, s.rejectData, s.holdData
		s.mu.Unlock()
		if drop {
			return false
		}
		if hold != nil {
			<-hold
		}
		if code != 0 {
			ss.reply(code, "5.7.1 message refused")
			ss.reset()
			return true
		}
		s.mu.Lock()
		s.messages = append(s.messages, Message{From: *ss.from, To: ss.to, Params: ss.params, Data: data})
		n := len(s.messages)
		s.mu.Unlock()
		ss.reset()
		ss.reply(250, fmt.Sprintf("2.0.0 Ok: queued as Q%d", n))
	case "RSET":
		ss.reset()
		ss.reply(250, "2.0.0 ok")
	case "NOOP":
		ss.reply(250, "2.0.0 ok")
	case "QUIT":
		ss.reply(221, "2.0.0 bye")
		return false
	default:
		ss.reply(502, "5.5.2 not implemented")
	}
	return true
}

// auth reads a PLAIN or LOGIN exchange. It returns "*" as the user name for
// a client that cancelled, and false for a broken connection.
func (ss *session) auth(arg string) (user, pass string, ok bool) {
	mech, initial, _ := strings.Cut(arg, " ")
	read := func(prompt string) (string, bool) {
		ss.text.PrintfLine("334 %s", prompt)
		line, err := ss.text.ReadLine()
		if err != nil {
			return "", false
		}
		if line == "*" {
			return "*", true
		}
		b, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			return "", true
		}
		return string(b), true
	}
	switch strings.ToUpper(mech) {
	case "PLAIN":
		var data string
		if initial != "" {
			b, err := base64.StdEncoding.DecodeString(initial)
			if err != nil {
				return "", "", true
			}
			data = string(b)
		} else {
			var ok bool
			if data, ok = read(""); !ok {
				return "", "", false
			}
			if data == "*" {
				return "*", "", true
			}
		}
		parts := strings.Split(data, "\x00")
		if len(parts) != 3 {
			return "", "", true
		}
		return parts[1], parts[2], true
	case "LOGIN":
		u, ok := read(base64.StdEncoding.EncodeToString([]byte("Username:")))
		if !ok || u == "*" {
			return "*", "", ok
		}
		p, ok := read(base64.StdEncoding.EncodeToString([]byte("Password:")))
		if !ok || p == "*" {
			return "*", "", ok
		}
		return u, p, true
	}
	ss.reply(504, "5.5.4 unknown mechanism")
	return "*", "", true
}

// path reads "FROM:<addr> params" or "TO:<addr> params".
func path(arg, prefix string) (string, []string, bool) {
	if len(arg) < len(prefix) || !strings.EqualFold(arg[:len(prefix)], prefix) {
		return "", nil, false
	}
	rest := strings.TrimSpace(arg[len(prefix):])
	if !strings.HasPrefix(rest, "<") {
		return "", nil, false
	}
	end := strings.IndexByte(rest, '>')
	if end < 0 {
		return "", nil, false
	}
	return rest[1:end], strings.Fields(rest[end+1:]), true
}

// Header returns the value of the first header field of a message with
// the given name, and whether there is one.
func Header(data []byte, name string) (string, bool) {
	r := textproto.NewReader(bufio.NewReader(bytes.NewReader(data)))
	h, err := r.ReadMIMEHeader()
	if err != nil && len(h) == 0 {
		return "", false
	}
	v, ok := h[textproto.CanonicalMIMEHeaderKey(name)]
	if !ok || len(v) == 0 {
		return "", false
	}
	return v[0], true
}

// credentials makes a self-signed certificate for the loopback address,
// valid for a day.
func credentials(tb testing.TB) (*tls.Config, *x509.CertPool) {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "smtptest"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		tb.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		tb.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}}}, roots
}
