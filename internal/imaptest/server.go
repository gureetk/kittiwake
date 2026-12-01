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
	"slices"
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
	noCopyID bool // leave COPYUID and APPENDUID out of answers
	refused  map[string]imap.ResponseCode

	// folders lists the folders, with what the in-memory mailbox cannot
	// say about them itself. See session.List.
	folders map[string]*folder
	hidden  map[string]bool // left out of LIST answers
}

// folder is what the server remembers about a folder for listing it.
type folder struct {
	specialUse []imap.MailboxAttr
	subscribed bool
}

// detailMode is what the server does when asked about a message.
type detailMode int

const (
	answerDetails detailMode = iota
	refuseDetails
	dropOnDetails
)

// Option changes how a Server behaves from the start.
type Option func(*imapserver.Options)

// WithCaps makes the server advertise extensions beyond IMAP4rev1, such as
// LIST-EXTENDED or SPECIAL-USE, and support them where the library can.
func WithCaps(caps ...imap.Cap) Option {
	return func(o *imapserver.Options) {
		o.Caps = imap.CapSet{imap.CapIMAP4rev1: {}}
		for _, c := range caps {
			o.Caps[c] = struct{}{}
		}
	}
}

// NewServer starts a server that stops when the test ends.
func NewServer(tb testing.TB, options ...Option) *Server {
	tb.Helper()
	s := &Server{
		tb:       tb,
		creds:    newCredentials(tb),
		user:     imapmemserver.NewUser(Username, Password),
		password: Password,
		folders:  map[string]*folder{"INBOX": {}},
	}
	if err := s.user.Create("INBOX", nil); err != nil {
		tb.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s.ln = ln
	opts := &imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &session{srv: s}, nil, nil
		},
		Logger:      log.New(io.Discard, "", 0),
		DebugWriter: &s.wire,
	}
	for _, o := range options {
		o(opts)
	}
	s.imap = imapserver.New(opts)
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
	s.created(name)
}

func (s *Server) created(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.folders[name] == nil {
		s.folders[name] = &folder{}
	}
}

func (s *Server) deleted(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.folders, name)
}

func (s *Server) subscribed(name string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.folders[name]; f != nil {
		f.subscribed = on
	}
}

// CreateSpecialFolder adds an empty folder with a special-use attribute,
// such as imap.MailboxAttrSent. The server lists the attribute when it was
// started with SPECIAL-USE among its capabilities.
func (s *Server) CreateSpecialFolder(name string, use imap.MailboxAttr) {
	s.tb.Helper()
	s.CreateFolder(name)
	s.mu.Lock()
	s.folders[name].specialUse = []imap.MailboxAttr{use}
	s.mu.Unlock()
}

// RenameFolder renames a folder, as another mail client would.
func (s *Server) RenameFolder(oldName, newName string) {
	s.tb.Helper()
	if err := s.rename(oldName, newName); err != nil {
		s.tb.Fatal(err)
	}
}

// rename renames a folder and the folders under it, as RFC 3501 requires
// and the in-memory mailbox does not do by itself.
func (s *Server) rename(oldName, newName string) error {
	if err := s.user.Rename(oldName, newName, nil); err != nil {
		return err
	}
	s.mu.Lock()
	var inferiors []string
	for name := range s.folders {
		if strings.HasPrefix(name, oldName+"/") {
			inferiors = append(inferiors, name)
		}
	}
	s.mu.Unlock()
	for _, name := range inferiors {
		if err := s.user.Rename(name, newName+strings.TrimPrefix(name, oldName), nil); err != nil {
			return err
		}
	}
	s.renamed(oldName, newName)
	return nil
}

// renamed moves what the server remembers about a folder, and the folders
// within it, to the new name.
func (s *Server) renamed(oldName, newName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, f := range s.folders {
		switch {
		case name == oldName:
			delete(s.folders, name)
			s.folders[newName] = f
		case strings.HasPrefix(name, oldName+"/"):
			delete(s.folders, name)
			s.folders[newName+strings.TrimPrefix(name, oldName)] = f
		}
	}
	if oldName == "INBOX" {
		s.folders["INBOX"] = &folder{} // renaming the inbox leaves an empty one
	}
}

// HideFromList makes the server leave a folder out when it lists folders,
// as a confused server might, until it is called again with false.
func (s *Server) HideFromList(name string, hide bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hidden == nil {
		s.hidden = make(map[string]bool)
	}
	s.hidden[name] = hide
}

// Subscribe subscribes to a folder, as another mail client would.
func (s *Server) Subscribe(name string) {
	s.tb.Helper()
	if err := s.user.Subscribe(name); err != nil {
		s.tb.Fatal(err)
	}
	s.subscribed(name, true)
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
	if err := s.user.Create(name, nil); err != nil {
		s.tb.Fatal(err)
	}
}

// Deliver adds a message to a folder, as arriving mail would, and returns
// its UID. The message is from "Sender <sender@example.org>" and its subject
// is "Test message".
func (s *Server) Deliver(folder string) uint32 {
	s.tb.Helper()
	return s.DeliverMessage(folder, message)
}

// DeliverAt adds the given message to a folder as received at the given
// time, and returns its UID.
func (s *Server) DeliverAt(folder, text string, when time.Time) uint32 {
	s.tb.Helper()
	data, err := s.user.Append(folder, strings.NewReader(text), &imap.AppendOptions{Time: when})
	if err != nil {
		s.tb.Fatal(err)
	}
	return uint32(data.UID)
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

// SetFlags replaces the flags of a message, as another mail client would.
func (s *Server) SetFlags(folder string, uid uint32, flags ...imap.Flag) {
	s.tb.Helper()
	other := imapmemserver.NewUserSession(s.user)
	defer other.Close()
	if _, err := other.Select(folder, &imap.SelectOptions{}); err != nil {
		s.tb.Fatal(err)
	}
	set := &imap.StoreFlags{Op: imap.StoreFlagsSet, Silent: true, Flags: flags}
	if flags == nil {
		set.Flags = []imap.Flag{}
	}
	if err := other.Store(nil, imap.UIDSetNum(imap.UID(uid)), set, nil); err != nil {
		s.tb.Fatal(err)
	}
}

// Move moves messages to another folder, as another mail client without
// the MOVE extension would: it copies them, then deletes the originals. It
// returns the messages' UIDs in the folder they moved to.
func (s *Server) Move(from, to string, uids ...uint32) []uint32 {
	s.tb.Helper()
	other := imapmemserver.NewUserSession(s.user)
	defer other.Close()
	if _, err := other.Select(from, &imap.SelectOptions{}); err != nil {
		s.tb.Fatal(err)
	}
	var set imap.UIDSet
	for _, uid := range uids {
		set.AddNum(imap.UID(uid))
	}
	copied, err := other.Copy(set, to)
	if err != nil {
		s.tb.Fatal(err)
	}
	s.Remove(from, uids...)
	var moved []uint32
	for _, r := range copied.DestUIDs {
		for uid := r.Start; uid <= r.Stop; uid++ {
			moved = append(moved, uint32(uid))
		}
	}
	return moved
}

// HideCopyUIDs makes the server leave COPYUID and APPENDUID out of its
// answers to COPY and APPEND, as a server without UIDPLUS may, so that a
// client cannot tell where the messages went.
func (s *Server) HideCopyUIDs(hide bool) {
	s.mu.Lock()
	s.noCopyID = hide
	s.mu.Unlock()
}

// Refuse makes the server answer NO, with the given response code, to a
// command that changes the mailbox: APPEND, COPY, MOVE, STORE, CREATE,
// RENAME, DELETE or SUBSCRIBE. An empty code makes it carry the command
// out again.
func (s *Server) Refuse(command string, code imap.ResponseCode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused == nil {
		s.refused = make(map[string]imap.ResponseCode)
	}
	if code == "" {
		delete(s.refused, command)
	} else {
		s.refused[command] = code
	}
}

// refusal returns the answer to a command the server has been told to
// refuse, or nil.
func (s *Server) refusal(command string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if code, ok := s.refused[command]; ok {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: code, Text: "refused: " + refusalText}
	}
	return nil
}

// refusalText is in every refusal Refuse asks for, so that a test can tell
// where the server's own words end up.
const refusalText = "the server's own words"

// RefusalText returns the text in every refusal that Refuse asks for.
func RefusalText() string { return refusalText }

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

func (sess *session) Store(w *imapserver.FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error {
	if err := sess.srv.refusal("STORE"); err != nil {
		return err
	}
	return sess.UserSession.Store(w, numSet, flags, options)
}

func (sess *session) Move(w *imapserver.MoveWriter, numSet imap.NumSet, dest string) error {
	if err := sess.srv.refusal("MOVE"); err != nil {
		return err
	}
	return sess.UserSession.Move(w, numSet, dest)
}

func (sess *session) Copy(numSet imap.NumSet, dest string) (*imap.CopyData, error) {
	if err := sess.srv.refusal("COPY"); err != nil {
		return nil, err
	}
	data, err := sess.UserSession.Copy(numSet, dest)
	sess.srv.mu.Lock()
	hide := sess.srv.noCopyID
	sess.srv.mu.Unlock()
	if hide {
		return nil, err
	}
	return data, err
}

func (sess *session) Append(mailbox string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	if err := sess.srv.refusal("APPEND"); err != nil {
		io.Copy(io.Discard, r)
		return nil, err
	}
	data, err := sess.UserSession.Append(mailbox, r, options)
	sess.srv.mu.Lock()
	hide := sess.srv.noCopyID
	sess.srv.mu.Unlock()
	if hide {
		return nil, err
	}
	return data, err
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

// List lists the folders the server knows, with their special-use
// attributes, which the in-memory mailbox has no place for.
func (sess *session) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	if options == nil {
		options = &imap.ListOptions{}
	}
	srv := sess.srv
	srv.mu.Lock()
	var names []string
	for name := range srv.folders {
		if srv.hidden[name] {
			continue
		}
		for _, pattern := range patterns {
			if imapserver.MatchList(name, '/', ref, pattern) {
				names = append(names, name)
				break
			}
		}
	}
	slices.Sort(names)
	var list []imap.ListData
	for _, name := range names {
		f := srv.folders[name]
		data := imap.ListData{Mailbox: name, Delim: '/'}
		if f.subscribed && (options.ReturnSubscribed || options.SelectSubscribed) {
			data.Attrs = append(data.Attrs, imap.MailboxAttrSubscribed)
		}
		if options.ReturnSpecialUse || options.SelectSpecialUse {
			data.Attrs = append(data.Attrs, f.specialUse...)
		}
		if (options.SelectSubscribed && !f.subscribed) || (options.SelectSpecialUse && len(f.specialUse) == 0) {
			continue
		}
		list = append(list, data)
	}
	srv.mu.Unlock()

	for i := range list {
		if options.ReturnStatus != nil {
			status, err := srv.user.Status(list[i].Mailbox, options.ReturnStatus)
			if err != nil {
				return err
			}
			list[i].Status = status
		}
		if err := w.WriteList(&list[i]); err != nil {
			return err
		}
	}
	return nil
}

func (sess *session) Create(name string, options *imap.CreateOptions) error {
	if err := sess.srv.refusal("CREATE"); err != nil {
		return err
	}
	if err := sess.UserSession.Create(name, options); err != nil {
		return err
	}
	sess.srv.created(name)
	return nil
}

func (sess *session) Delete(name string) error {
	if err := sess.srv.refusal("DELETE"); err != nil {
		return err
	}
	if err := sess.UserSession.Delete(name); err != nil {
		return err
	}
	sess.srv.deleted(name)
	return nil
}

func (sess *session) Rename(oldName, newName string, options *imap.RenameOptions) error {
	if err := sess.srv.refusal("RENAME"); err != nil {
		return err
	}
	return sess.srv.rename(oldName, newName)
}

func (sess *session) Subscribe(name string) error {
	if err := sess.srv.refusal("SUBSCRIBE"); err != nil {
		return err
	}
	if err := sess.UserSession.Subscribe(name); err != nil {
		return err
	}
	sess.srv.subscribed(name, true)
	return nil
}

func (sess *session) Unsubscribe(name string) error {
	if err := sess.UserSession.Unsubscribe(name); err != nil {
		return err
	}
	sess.srv.subscribed(name, false)
	return nil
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
