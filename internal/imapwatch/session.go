package imapwatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/gureetk/kittiwake/internal/charset"
	"github.com/gureetk/kittiwake/internal/imapconn"
)

// maxBatch bounds how many UIDs one event carries. A search result arrives
// as ranges, so without a bound a confused server could describe billions of
// messages in a few bytes. A larger result is delivered in several events.
const maxBatch = 10000

// session is one connection to the server, from dial to disconnect.
type session struct {
	w      *Watcher
	c      *imapconn.Conn
	client *imapclient.Client // c.Client

	// grew is signalled when the server reports that the folder holds more
	// messages than before, and changed when it reports a deletion or a
	// change of flags.
	grew    chan struct{}
	changed chan struct{}

	// pending is a change taken from changed that has not been reported
	// yet. Only the watcher's goroutine touches it.
	pending bool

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

	s := &session{w: w, grew: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	c, err := imapconn.Dial(ctx, imapconn.Options{
		Addr:           w.opts.Addr,
		DialTimeout:    w.dialTimeout,
		CommandTimeout: w.commandTimeout,
		Handler: &imapclient.UnilateralDataHandler{
			Mailbox: s.onMailbox,
			Expunge: s.onExpunge,
			Fetch:   s.onFetch,
		},
		// A character set that is not known is reported as unsupported.
		// The text is then left encoded, which readable turns into
		// "nothing known", so that nobody is shown a line of gibberish.
		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
		TLSConfig:   w.opts.TLSConfig,
	})
	if err != nil {
		return 0, err
	}
	s.c, s.client = c, c.Client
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
			s.c.Cut()
		}
	}()

	defer s.c.Logout()
	if err := s.c.Login(w.opts.Username, password); err != nil {
		return 0, err
	}
	if err := s.open(); err != nil {
		return 0, err
	}
	started := time.Now()
	err = s.watch(ctx)
	return time.Since(started), err
}

// open selects the folder read-only and works out where to resume.
func (s *session) open() error {
	w := s.w

	// Asked again here because a server may list more once logged in.
	caps, err := s.c.Caps()
	if err != nil {
		return err
	}
	if !caps.Has(imap.CapIdle) {
		return imapconn.Persistent(errors.New("the server does not support IDLE, which Kittiwake needs to hear about new mail"))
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
		if s.takeChange() {
			s.w.emit(Changed, nil, nil)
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
	var refused *imapconn.ServerError
	switch {
	case err == nil:
	case errors.As(err, &refused) && refused.Kind != imap.StatusResponseTypeBye:
		s.w.log.Warn("the server would not say who new mail is from, so it is reported without that", "error", err)
		if refused.Text != "" {
			s.w.log.Debug("server response", "text", refused.Text)
		}
		return nil, nil
	case refused != nil || errors.Is(err, imapconn.ErrNoAnswer):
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
	case <-s.changed:
		s.pending = true
		return nil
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
	case <-s.changed:
		s.pending = true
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
	s.change()
}

// onFetch runs when the server volunteers data about a message, which
// during IDLE means its flags changed. The data is read to the end, as the
// client library requires, and nothing of it is kept.
func (s *session) onFetch(msg *imapclient.FetchMessageData) {
	flags := false
	for item := msg.Next(); item != nil; item = msg.Next() {
		if _, ok := item.(imapclient.FetchItemDataFlags); ok {
			flags = true
		}
		if lit, ok := item.(imapclient.FetchItemDataBodySection); ok && lit.Literal != nil {
			_, _ = io.Copy(io.Discard, lit.Literal) // a broken connection shows elsewhere
		}
	}
	if flags {
		s.change()
	}
}

// change notes a deletion or a change of flags, if anyone asked to hear of
// them.
func (s *session) change() {
	if !s.w.opts.Changes {
		return
	}
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// takeChange reports whether a change is waiting to be reported, and
// clears it.
func (s *session) takeChange() bool {
	select {
	case <-s.changed:
		s.pending = true
	default:
	}
	p := s.pending
	s.pending = false
	return p
}

// do runs one exchange with the server under the time limit.
func (s *session) do(action string, fn func() error) error { return s.c.Do(action, fn) }

func (s *session) signal() {
	select {
	case s.grew <- struct{}{}:
	default:
	}
}

func capList(caps imap.CapSet) string {
	names := make([]string, 0, len(caps))
	for c := range caps {
		names = append(names, string(c))
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}
