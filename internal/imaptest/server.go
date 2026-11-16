// Package imaptest runs throwaway IMAP servers inside tests.
//
// Server is a working in-memory mailbox with switches for the failures a
// client has to survive. Scripted says exactly what a test tells it to, for
// behaviour that a well-behaved server cannot be made to show.
//
// Both listen on the loopback interface with a certificate made for the
// occasion. Nothing here talks to a real mailbox.
package imaptest

import (
	"bytes"
	"crypto/tls"
	"io"
	"log"
	"net"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// The one account a Server knows.
const (
	Username = "user@example.org"
	Password = "correct horse battery staple"
)

// message is what Deliver puts in a folder.
const message = "From: Sender <sender@example.org>\r\n" +
	"To: User <user@example.org>\r\n" +
	"Subject: Test message\r\n" +
	"\r\n" +
	"This is a test.\r\n"

// Server is an in-memory IMAP server holding one account with an empty
// inbox. It is built on the server half of the IMAP library, so it speaks
// the real protocol.
type Server struct {
	tb    testing.TB
	ln    net.Listener
	imap  *imapserver.Server
	creds credentials
	user  *imapmemserver.User
	wire  transcript

	accepted atomic.Int64
	logins   atomic.Int64
	idles    atomic.Int64
	fetches  atomic.Int64

	mu       sync.Mutex
	password string
	conns    []net.Conn
	gate     chan struct{} // not nil while the server is held
	muted    bool
	details  detailMode
}

// detailMode is what the server does when asked about a message.
type detailMode int

const (
	answerDetails detailMode = iota
	refuseDetails
	dropOnDetails
)

// NewServer starts a server that stops when the test ends.
func NewServer(tb testing.TB) *Server {
	tb.Helper()
	s := &Server{
		tb:       tb,
		creds:    newCredentials(tb),
		user:     imapmemserver.NewUser(Username, Password),
		password: Password,
	}
	if err := s.user.Create("INBOX", nil); err != nil {
		tb.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s.ln = ln
	s.imap = imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &session{srv: s}, nil, nil
		},
		Logger:      log.New(io.Discard, "", 0),
		DebugWriter: &s.wire,
	})
	// Connections are tracked beneath TLS, so that DropConnections can cut
	// them the way a network failure would.
	go s.imap.Serve(tls.NewListener(&trackingListener{Listener: ln, srv: s}, s.creds.server))

	tb.Cleanup(func() {
		s.release()
		s.imap.Close()
	})
	return s
}

// Addr returns the server's address as host:port.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// TLSConfig returns client settings that trust the server's certificate.
func (s *Server) TLSConfig() *tls.Config { return s.creds.client() }

// SetPassword changes the password the server accepts.
func (s *Server) SetPassword(password string) {
	s.mu.Lock()
	s.password = password
	s.mu.Unlock()
}

// CreateFolder adds an empty folder.
func (s *Server) CreateFolder(name string) {
	s.tb.Helper()
	if err := s.user.Create(name, nil); err != nil {
		s.tb.Fatal(err)
	}
}

// ReplaceFolder deletes a folder and creates it again, empty. Its messages
// are then numbered from 1 under a new UIDVALIDITY, which is what a client
// sees after a server rebuilds a folder. Connections that have the old
// folder open keep seeing it until they reconnect.
func (s *Server) ReplaceFolder(name string) {
	s.tb.Helper()
	if err := s.user.Delete(name); err != nil {
		s.tb.Fatal(err)
	}
	s.CreateFolder(name)
}

// Deliver adds a message to a folder, as arriving mail would, and returns
// its UID. The message is from "Sender <sender@example.org>" and its subject
// is "Test message".
func (s *Server) Deliver(folder string) uint32 {
	s.tb.Helper()
	return s.DeliverMessage(folder, message)
}

// DeliverMessage adds the given message to a folder and returns its UID.
// The text is a whole message as it travels: header lines, an empty line and
// the body, with lines ending in "\r\n".
func (s *Server) DeliverMessage(folder, text string) uint32 {
	s.tb.Helper()
	data, err := s.user.Append(folder, strings.NewReader(text), &imap.AppendOptions{})
	if err != nil {
		s.tb.Fatal(err)
	}
	return uint32(data.UID)
}

// Remove deletes messages from a folder, as another mail client would.
func (s *Server) Remove(folder string, uids ...uint32) {
	s.tb.Helper()
	other := imapmemserver.NewUserSession(s.user)
	defer other.Close()
	if _, err := other.Select(folder, &imap.SelectOptions{}); err != nil {
		s.tb.Fatal(err)
	}
	var set imap.UIDSet
	for _, uid := range uids {
		set.AddNum(imap.UID(uid))
	}
	deleted := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := other.Store(nil, set, deleted, nil); err != nil {
		s.tb.Fatal(err)
	}
	if err := other.Expunge(nil, &set); err != nil {
		s.tb.Fatal(err)
	}
}

// DropConnections cuts every open connection without a goodbye.
func (s *Server) DropConnections() {
	s.mu.Lock()
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()
	for _, conn := range conns {
		conn.Close()
	}
}

// Hold makes the server stop answering logins, folder opens, searches and
// requests for message details, and stop confirming the end of IDLE, until
// release is called. Connections stay open, as with a server that has hung.
func (s *Server) Hold() (release func()) {
	s.mu.Lock()
	if s.gate == nil {
		s.gate = make(chan struct{})
	}
	s.mu.Unlock()
	return s.release
}

func (s *Server) release() {
	s.mu.Lock()
	if s.gate != nil {
		close(s.gate)
		s.gate = nil
	}
	s.mu.Unlock()
}

// wait blocks while the server is held.
func (s *Server) wait() {
	s.mu.Lock()
	gate := s.gate
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
}

// SetMuted stops the server from announcing changes to a folder, while
// still answering questions about it truthfully.
func (s *Server) SetMuted(muted bool) {
	s.mu.Lock()
	s.muted = muted
	s.mu.Unlock()
}

func (s *Server) isMuted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.muted
}

// RefuseDetails makes the server answer NO when asked about a message,
// until it is called again with false.
func (s *Server) RefuseDetails(refuse bool) { s.setDetails(refuse, refuseDetails) }

// DropOnDetails makes the server cut every connection when asked about a
// message, until it is called again with false.
func (s *Server) DropOnDetails(drop bool) { s.setDetails(drop, dropOnDetails) }

func (s *Server) setDetails(on bool, mode detailMode) {
	s.mu.Lock()
	if on {
		s.details = mode
	} else {
		s.details = answerDetails
	}
	s.mu.Unlock()
}

// Connections returns how many connections the server has accepted.
func (s *Server) Connections() int { return int(s.accepted.Load()) }

// Logins returns how many times a client has tried to log in.
func (s *Server) Logins() int { return int(s.logins.Load()) }

// Idles returns how many times a client has entered IDLE.
func (s *Server) Idles() int { return int(s.idles.Load()) }

// DetailRequests returns how many times a client has asked about messages.
func (s *Server) DetailRequests() int { return int(s.fetches.Load()) }

// Transcript returns everything sent and received so far, on all
// connections together.
func (s *Server) Transcript() string { return s.wire.String() }

// commandRE matches the start of a command line. Commands and the server's
// final answers both begin with a tag, so Commands tells them apart by what
// follows it.
var commandRE = regexp.MustCompile(`(?m)^T[0-9]+ (UID [A-Za-z]+|[A-Za-z]+)`)

// Commands returns the names of the commands clients have sent so far, in
// upper case and with "UID" commands as "UID SEARCH" and the like.
func (s *Server) Commands() []string {
	var names []string
	for _, match := range commandRE.FindAllStringSubmatch(s.Transcript(), -1) {
		switch name := strings.ToUpper(match[1]); name {
		case "OK", "NO", "BAD":
			// an answer from the server
		default:
			names = append(names, name)
		}
	}
	return names
}

// session adds the server's switches and counters to the in-memory mailbox.
type session struct {
	*imapmemserver.UserSession // nil until logged in
	srv                        *Server
}

func (sess *session) Close() error {
	if sess.UserSession == nil {
		return nil
	}
	return sess.UserSession.Close()
}

func (sess *session) Login(username, password string) error {
	sess.srv.logins.Add(1)
	sess.srv.wait()

	sess.srv.mu.Lock()
	want := sess.srv.password
	sess.srv.mu.Unlock()
	if username != Username || password != want {
		return imapserver.ErrAuthFailed
	}
	sess.UserSession = imapmemserver.NewUserSession(sess.srv.user)
	return nil
}

func (sess *session) Select(mailbox string, options *imap.SelectOptions) (*imap.SelectData, error) {
	sess.srv.wait()
	return sess.UserSession.Select(mailbox, options)
}

func (sess *session) Search(kind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	sess.srv.wait()
	return sess.UserSession.Search(kind, criteria, options)
}

func (sess *session) Fetch(w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	sess.srv.fetches.Add(1)
	sess.srv.wait()

	sess.srv.mu.Lock()
	mode := sess.srv.details
	sess.srv.mu.Unlock()
	switch mode {
	case refuseDetails:
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: "FETCH is not available"}
	case dropOnDetails:
		sess.srv.DropConnections()
		return io.ErrClosedPipe
	}
	return sess.UserSession.Fetch(w, numSet, options)
}

func (sess *session) Poll(w *imapserver.UpdateWriter, allowExpunge bool) error {
	if sess.srv.isMuted() {
		return nil
	}
	return sess.UserSession.Poll(w, allowExpunge)
}

// Idle announces changes until the client ends IDLE.
//
// It looks for changes on a short timer instead of using the library's own
// IDLE, which only announces changes made after it has started. A change
// that lands between two commands would then go unannounced, where a real
// server reports it as IDLE begins.
func (sess *session) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	sess.srv.idles.Add(1)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for stopped := false; !stopped; {
		if err := sess.Poll(w, true); err != nil {
			return err
		}
		select {
		case <-stop:
			stopped = true
		case <-ticker.C:
		}
	}
	sess.srv.wait()
	return nil
}

// trackingListener remembers accepted connections.
type trackingListener struct {
	net.Listener
	srv *Server
}

func (l *trackingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.srv.accepted.Add(1)
	l.srv.mu.Lock()
	l.srv.conns = append(l.srv.conns, conn)
	l.srv.mu.Unlock()
	return conn, nil
}

// transcript collects wire data from several connections.
type transcript struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *transcript) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.Write(p)
}

func (t *transcript) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
