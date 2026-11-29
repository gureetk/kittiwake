package imapwatch

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"mime"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
)

// maxBatch bounds how many UIDs one event carries. A search result arrives
// as ranges, so without a bound a confused server could describe billions of
// messages in a few bytes. A larger result is delivered in several events.
const maxBatch = 10000

// session is one connection to the server, from dial to disconnect.
type session struct {
	w      *Watcher
	conn   net.Conn
	client *imapclient.Client

	// grew is signalled when the server reports that the folder holds more
	// messages than before.
	grew chan struct{}

	mu       sync.Mutex
	messages uint32 // the folder's message count as the server last gave it
}

// session runs one connection until it ends or ctx is cancelled. uptime is
// how long the folder was watched, and is zero if it never got that far.
func (w *Watcher) session(ctx context.Context) (uptime time.Duration, err error) {
	password, err := w.opts.Password()
	if err != nil {
		return 0, persistent(fmt.Errorf("reading the password: %w", err))
	}

	conn, err := w.dial(ctx)
	if err != nil {
		return 0, err
	}
	s := &session{w: w, conn: conn, grew: make(chan struct{}, 1)}
	s.client = imapclient.New(conn, &imapclient.Options{
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: s.onMailbox,
			Expunge: s.onExpunge,
		},
		WordDecoder: &mime.WordDecoder{CharsetReader: charsetReader},
	})
	defer s.client.Close()

	// On shutdown the session gets a moment to log out. After that the
	// connection is cut, so a silent server cannot hold up the exit.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		select {
		case <-done:
		case <-time.After(w.shutdownGrace):
			conn.Close()
		}
	}()

	defer s.bye()
	if err := s.login(password); err != nil {
		return 0, err
	}
	if err := s.open(); err != nil {
		return 0, err
	}
	started := time.Now()
	err = s.watch(ctx)
	return time.Since(started), err
}

// dial connects and completes the TLS handshake, so that nothing, the
// password least of all, is ever sent to a server that has not proved who
// it is.
func (w *Watcher) dial(ctx context.Context) (net.Conn, error) {
	cfg := &tls.Config{}
	if w.opts.TLSConfig != nil {
		cfg = w.opts.TLSConfig.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = w.host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	if cfg.NextProtos == nil {
		cfg.NextProtos = []string{"imap"}
	}

	ctx, cancel := context.WithTimeout(ctx, w.dialTimeout)
	defer cancel()
	dialer := tls.Dialer{Config: cfg}
	conn, err := dialer.DialContext(ctx, "tcp", w.opts.Addr)
	if err != nil {
		var notTLS tls.RecordHeaderError
		if errors.As(err, &notTLS) {
			return nil, persistent(fmt.Errorf("%s did not answer with TLS; Kittiwake needs a port that starts with TLS, usually 993", w.opts.Addr))
		}
		return nil, fmt.Errorf("connecting: %w", err)
	}
	return conn, nil
}

// login waits for the server's greeting and authenticates.
func (s *session) login(password string) error {
	if err := s.do("waiting for the greeting", s.client.WaitGreeting); err != nil {
		return err
	}
	if s.client.State() == imap.ConnStateAuthenticated {
		return nil // the server already knows who is connecting
	}

	caps, err := s.caps()
	if err != nil {
		return err
	}
	username := s.w.opts.Username
	switch {
	case caps.Has(imap.AuthCap(sasl.Plain)):
		return s.do("logging in", func() error {
			return s.client.Authenticate(sasl.NewPlainClient("", username, password))
		})
	case !caps.Has(imap.CapLoginDisabled):
		return s.do("logging in", func() error {
			return s.client.Login(username, password).Wait()
		})
	default:
		return persistent(errors.New("the server offers no way to log in that Kittiwake supports (PLAIN or LOGIN)"))
	}
}

// open selects the folder read-only and works out where to resume.
func (s *session) open() error {
	w := s.w

	// Asked again here because a server may list more once logged in.
	caps, err := s.caps()
	if err != nil {
		return err
	}
	if !caps.Has(imap.CapIdle) {
		return persistent(errors.New("the server does not support IDLE, which Kittiwake needs to hear about new mail"))
	}

	var data *imap.SelectData
	err = s.do("opening the folder", func() (err error) {
		data, err = s.client.Select(w.opts.Folder, &imap.SelectOptions{ReadOnly: true}).Wait()
		return err
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.messages = data.NumMessages
	s.mu.Unlock()

	switch {
	case !w.primed:
		if err := s.startFrom(data); err != nil {
			return err
		}
		w.log.Info("watching", "messages", data.NumMessages, "capabilities", capList(caps))
	case data.UIDValidity != w.uidValidity:
		// The server has rebuilt the folder and renumbered everything in it,
		// so there is no telling which messages are new. Start over.
		w.log.Warn("the server renumbered the folder; mail that arrived while disconnected cannot be told apart from older mail")
		if err := s.startFrom(data); err != nil {
			return err
		}
	case data.UIDNext != 0 && data.UIDNext <= w.lastUID:
		w.log.Warn("the server moved the folder's numbering backwards; starting over from its current state")
		if err := s.startFrom(data); err != nil {
			return err
		}
	default:
		w.log.Info("reconnected", "messages", data.NumMessages)
	}
	w.log.Debug("folder opened", "uidvalidity", w.uidValidity, "uidnext", uint32(data.UIDNext), "last_seen_uid", uint32(w.lastUID))
	return nil
}

// startFrom treats everything now in the folder as already seen, and says
// so with a Resync event.
func (s *session) startFrom(data *imap.SelectData) error {
	w := s.w
	var last imap.UID
	if data.UIDNext != 0 {
		last = data.UIDNext - 1
	} else {
		// Older servers may leave UIDNEXT out. The newest message, which
		// "*" stands for, gives the same answer.
		found, err := s.search(imap.UIDSet{{Start: 0, Stop: 0}})
		if err != nil {
			return err
		}
		last = highestUID(found)
	}
	w.primed, w.uidValidity, w.lastUID, w.undescribed = true, data.UIDValidity, last, 0
	w.emit(Resync, nil, nil)
	return nil
}

// watch reports new mail until the connection ends or ctx is cancelled.
func (s *session) watch(ctx context.Context) error {
	for ctx.Err() == nil {
		// Checking before each IDLE, and not only when the server announces
		// something, is what catches mail that arrived during an outage or
		// that the server never announced.
		if err := s.report(); err != nil {
			return err
		}
		if err := s.idle(ctx); err != nil {
			return err
		}
	}
	return nil
}

// report announces every message above the last UID seen.
func (s *session) report() error {
	w := s.w
	select {
	case <-s.grew: // the search below covers whatever this was about
	default:
	}
	if w.lastUID == math.MaxUint32 {
		return nil // the folder has run out of UIDs, so nothing can follow
	}

	found, err := s.search(imap.UIDSet{{Start: w.lastUID + 1, Stop: 0}})
	if err != nil {
		return err
	}
	uids, more := uidsAbove(found, w.lastUID, w.batch)
	if len(uids) == 0 {
		return nil
	}
	newest := imap.UID(uids[len(uids)-1])

	var messages []Message
	if len(uids) <= w.opts.Details && imap.UID(uids[0]) > w.undescribed {
		messages, err = s.describe(uids)
		if err != nil {
			// The connection is gone, and with it this attempt: the same
			// messages are found again once it is back. Describing them is
			// not tried a second time, though. If it is what broke the
			// connection, trying again would break the next one as well,
			// and no mail would ever be reported from then on.
			w.undescribed = newest
			return err
		}
	}

	w.lastUID = newest
	if more {
		s.signal()
	}
	w.emit(NewMail, uids, messages)
	return nil
}

// describe asks the server who the given messages are from and what their
// subjects are.
//
// A server that refuses is not an error: the mail is then reported without
// a description, which is better than not reporting it.
func (s *session) describe(uids []uint32) ([]Message, error) {
	var set imap.UIDSet
	for _, uid := range uids {
		set.AddNum(imap.UID(uid))
	}

	var fetched []*imapclient.FetchMessageBuffer
	err := s.do("reading who new mail is from", func() (err error) {
		fetched, err = s.client.Fetch(set, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
		return err
	})
	var refused *serverError
	switch {
	case err == nil:
	case errors.As(err, &refused) && refused.kind != imap.StatusResponseTypeBye:
		s.w.log.Warn("the server would not say who new mail is from, so it is reported without that", "error", err)
		if refused.text != "" {
			s.w.log.Debug("server response", "text", refused.text)
		}
		return nil, nil
	case refused != nil || errors.Is(err, errNoAnswer):
		return nil, err
	default:
		// What is left comes from the client library, which was reading
		// about a message when it failed. Its account of what went wrong
		// may quote a piece of what it read, and mail content has no place
		// in a log, so the account is not passed on.
		return nil, errors.New("the connection failed while reading who new mail is from")
	}

	messages := make([]Message, 0, len(fetched))
	for _, data := range fetched {
		if data.Envelope == nil || !slices.Contains(uids, uint32(data.UID)) {
			continue
		}
		m := Message{UID: uint32(data.UID), Subject: readable(data.Envelope.Subject)}
		for _, from := range data.Envelope.From {
			// An entry without an address marks the start or the end of a
			// named group of addresses.
			if address := from.Addr(); address != "" {
				m.FromName, m.FromAddress = readable(from.Name), readable(address)
				break
			}
		}
		messages = append(messages, m)
	}
	slices.SortFunc(messages, func(a, b Message) int { return cmp.Compare(a.UID, b.UID) })
	return messages, nil
}

// search returns the UIDs in the folder that fall within set.
func (s *session) search(set imap.UIDSet) (imap.NumSet, error) {
	var data *imap.SearchData
	err := s.do("checking for new mail", func() (err error) {
		data, err = s.client.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{set}}, nil).Wait()
		return err
	})
	if err != nil {
		return nil, err
	}
	return data.All, nil
}

// uidsAbove returns the UIDs in set that are greater than after, in
// ascending order and at most limit of them. more reports that some were
// left out.
//
// The filter matters: a search for "n:*" always matches the newest message,
// even when its UID is below n.
func uidsAbove(set imap.NumSet, after imap.UID, limit int) (uids []uint32, more bool) {
	type span struct{ lo, hi uint64 }
	var spans []span
	ranges, _ := set.(imap.UIDSet)
	for _, r := range ranges {
		lo, hi := uint64(r.Start), uint64(r.Stop)
		if lo == 0 || hi == 0 {
			continue // "*" has no place in a result
		}
		if lo > hi {
			lo, hi = hi, lo
		}
		if hi <= uint64(after) {
			continue
		}
		spans = append(spans, span{max(lo, uint64(after)+1), hi})
	}
	slices.SortFunc(spans, func(a, b span) int {
		switch {
		case a.lo < b.lo:
			return -1
		case a.lo > b.lo:
			return 1
		}
		return 0
	})

	var next uint64 // the lowest UID not yet covered
	for _, sp := range spans {
		for uid := max(sp.lo, next); uid <= sp.hi; uid++ {
			if len(uids) == limit {
				return uids, true
			}
			uids = append(uids, uint32(uid))
		}
		next = max(next, sp.hi+1)
	}
	return uids, false
}

// highestUID returns the largest UID in set, or zero if there is none.
func highestUID(set imap.NumSet) imap.UID {
	var highest imap.UID
	ranges, _ := set.(imap.UIDSet)
	for _, r := range ranges {
		highest = max(highest, r.Start, r.Stop)
	}
	return highest
}

// idle keeps the connection in IDLE until the server reports growth, the
// refresh is due, ctx is cancelled or the connection ends.
func (s *session) idle(ctx context.Context) error {
	select {
	case <-s.grew:
		return nil // reported while the last command was running
	default:
	}

	var cmd *imapclient.IdleCommand
	err := s.do("starting IDLE", func() (err error) {
		cmd, err = s.client.Idle()
		return err
	})
	if err != nil {
		return err
	}

	refresh := time.NewTimer(s.w.idleRefresh)
	defer refresh.Stop()
	select {
	case <-s.grew:
	case <-refresh.C:
	case <-ctx.Done():
	case <-s.client.Closed():
	}

	return s.do("ending IDLE", func() error {
		if err := cmd.Close(); err != nil {
			return err
		}
		return cmd.Wait()
	})
}

// onMailbox runs on the client's read goroutine when the server volunteers
// the state of the folder.
func (s *session) onMailbox(data *imapclient.UnilateralDataMailbox) {
	if data.NumMessages == nil {
		return
	}
	s.mu.Lock()
	grew := *data.NumMessages > s.messages
	s.messages = *data.NumMessages
	s.mu.Unlock()

	// Only growth counts. Some servers repeat the current count after every
	// command, and treating that as news would mean checking in a loop.
	if grew {
		s.signal()
	}
}

// onExpunge keeps the count right when a message is removed, so that a
// delivery straight after a deletion still registers as growth.
func (s *session) onExpunge(uint32) {
	s.mu.Lock()
	if s.messages > 0 {
		s.messages--
	}
	s.mu.Unlock()
}

func (s *session) signal() {
	select {
	case s.grew <- struct{}{}:
	default:
	}
}

// caps returns the server's capabilities, asking for them if need be.
func (s *session) caps() (imap.CapSet, error) {
	var caps imap.CapSet
	err := s.do("reading the server's capabilities", func() error {
		if caps = s.client.Caps(); caps == nil {
			return errors.New("the server did not list any")
		}
		return nil
	})
	return caps, err
}

func capList(caps imap.CapSet) string {
	names := make([]string, 0, len(caps))
	for c := range caps {
		names = append(names, string(c))
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

// bye logs out if the connection is still up. It is a courtesy to the
// server, and nothing depends on it working.
func (s *session) bye() {
	if s.closed() {
		return
	}
	_ = s.do("logging out", s.client.Logout().Wait)
}

func (s *session) closed() bool {
	select {
	case <-s.client.Closed():
		return true
	default:
		return false
	}
}

// do runs one exchange with the server under a time limit. The client
// library waits without limit for an answer that never starts, so when time
// runs out do closes the connection, which makes the pending call fail.
func (s *session) do(action string, fn func() error) error {
	timeout := s.w.commandTimeout
	watchdog := time.AfterFunc(timeout, func() { s.conn.Close() })
	err := fn()
	if !watchdog.Stop() {
		return fmt.Errorf("%w within %s while %s", errNoAnswer, timeout, action)
	}
	if err == nil {
		return nil
	}

	var refused *imap.Error
	switch {
	case errors.As(err, &refused):
		answer := &serverError{action: action, kind: refused.Type, code: refused.Code, text: refused.Text}
		// NO and BAD mean the server understood and declined. Asking again
		// straight away will not change that, unless it says the cause is
		// temporary.
		if refused.Type != imap.StatusResponseTypeBye && refused.Code != imap.ResponseCodeUnavailable {
			return persistent(answer)
		}
		return answer
	case s.gone():
		return s.lost()
	default:
		return fmt.Errorf("%s: %w", action, err)
	}
}

// errNoAnswer starts the error for a server that took too long to answer.
var errNoAnswer = errors.New("no answer from the server")

// gone reports whether the connection has ended. An exchange can fail an
// instant before the client library marks its connection as closed, so gone
// allows a moment for that.
func (s *session) gone() bool {
	select {
	case <-s.client.Closed():
		return true
	case <-time.After(time.Second):
		return false
	}
}

// lost says why the connection ended. The client library only reveals the
// reason when it is closed.
func (s *session) lost() error {
	if err := s.client.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("connection lost: %w", err)
	}
	return errors.New("the server closed the connection")
}

// serverError is the server refusing a command. Its message leaves out the
// server's free-text explanation, which is kept for the debug log.
type serverError struct {
	action string
	kind   imap.StatusResponseType
	code   imap.ResponseCode
	text   string
}

func (e *serverError) Error() string {
	answer := string(e.kind)
	if e.code != "" {
		answer += " [" + string(e.code) + "]"
	}
	return fmt.Sprintf("the server answered %s while %s", answer, e.action)
}
