// Package imapread reads a mailbox for JMAP mode, over short-lived IMAP
// connections that are separate from the watcher's IDLE connections.
//
// Reading never changes the mailbox. Folders are opened with EXAMINE,
// which is read-only, and message content is fetched with BODY.PEEK, which
// leaves the \Seen flag alone. A test holds the Reader to an allowlist of
// commands. Changes go through a Writer, which uses the same connections
// and has an allowlist of its own.
//
// Connections are opened when needed, kept for a short while in case more
// work follows, and closed after that. A login the server refuses is not
// tried again for a while, however often the reader is asked, because
// repeated failed logins can get an account locked.
package imapread

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/gureetk/kittiwake/internal/imapconn"
)

// Defaults.
const (
	defaultMaxConns       = 2
	defaultIdleTimeout    = time.Minute
	defaultCommandTimeout = 30 * time.Second
	defaultDialTimeout    = 30 * time.Second

	// After a refused login, the reader waits this long before trying
	// again, doubling with each refusal up to the maximum.
	loginBackoffMin = time.Minute
	loginBackoffMax = 30 * time.Minute
)

// Options configures a Reader.
type Options struct {
	// Account labels log lines. It is not sent to the server.
	Account string

	// Addr is the server as host:port. TLS starts with the first byte.
	Addr string

	// Username is the login name.
	Username string

	// Password is called before every login, so a changed secret is picked
	// up without a restart.
	Password func() (string, error)

	// Logger receives connection and error messages. They carry the account
	// label and folder names, and never mail content or secrets. Logger
	// defaults to slog.Default.
	Logger *slog.Logger

	// TLSConfig replaces the default TLS settings. It exists for tests,
	// which have to trust a throwaway certificate.
	TLSConfig *tls.Config
}

// Reader reads one account's mailbox. It is safe for use by several
// goroutines at once.
type Reader struct {
	opts Options
	log  *slog.Logger

	maxConns       int
	idleTimeout    time.Duration
	commandTimeout time.Duration
	dialTimeout    time.Duration

	slots chan struct{} // one per connection that may be open

	mu     sync.Mutex
	idle   []*conn // open and unused, most recently used last
	closed bool

	// logins is shared with every reader set apart from this one.
	logins *logins
}

// logins is what the readers of one mailbox know between them about
// logging in. After a refusal none of them tries again for a while: the
// server counts refused logins whichever connection they come over.
type logins struct {
	mu        sync.Mutex
	refusals  int       // refused logins in a row
	refused   error     // the last refusal
	quietTill time.Time // no login before this time
}

// conn is one connection and what is known about it.
//
// A connection is used by one goroutine at a time: get hands it out and
// put takes it back, and a section being read through Open holds it until
// the reader is closed. What is known about it therefore needs no lock.
type conn struct {
	*imapconn.Conn
	caps     imap.CapSet
	lastUsed time.Time

	// examined is the folder this connection has open read-only, by an
	// EXAMINE sent from here, or the zero value if that is not known for
	// sure. See holds.
	examined examined
}

// examined is what the server said when a folder was opened read-only.
type examined struct {
	name     string
	validity uint32
	uidNext  uint32
}

// holds reports whether a read of content that cannot change, such as a
// message's structure or a section of it, may skip opening the folder
// again: the connection has the folder open read-only under the
// UIDVALIDITY the caller expects, and the message's UID is below the
// UIDNEXT the server gave when it was opened. Such a message was in the
// session's view from the start, or is gone. A message delivered since
// may not be in the view yet, as some servers bring a session up to date
// only at the end of a command, and opening the folder again shows it.
//
// The answer about a message that exists is the same however old the view
// is. An answer that the message is not there, or a refusal, has to be
// checked on a folder opened afresh.
//
// A server that gave no UIDNEXT left uidNext at zero, which no UID is
// below.
func (c *conn) holds(name string, validity, uid uint32) bool {
	e := c.examined
	return validity != 0 && e.name == name && e.validity == validity && uid < e.uidNext
}

// forget drops what is known about the folder the connection has open.
// A forgotten folder costs one EXAMINE; a wrongly remembered one, a wrong
// answer.
func (c *conn) forget() { c.examined = examined{} }

// Do is imapconn.Conn.Do. An exchange that fails leaves it unsure what
// the session has open, so the folder is forgotten.
func (c *conn) Do(action string, fn func() error) error {
	err := c.Conn.Do(action, fn)
	if err != nil {
		c.forget()
	}
	return err
}

// DoMoving is imapconn.Conn.DoMoving, and forgets as Do does.
func (c *conn) DoMoving(action string, fn func(more func(time.Duration)) error) error {
	err := c.Conn.DoMoving(action, fn)
	if err != nil {
		c.forget()
	}
	return err
}

// New checks opts and returns a Reader. Nothing connects until it is used.
func New(opts Options) (*Reader, error) {
	switch {
	case opts.Addr == "":
		return nil, errors.New("imapread: no address")
	case opts.Username == "":
		return nil, errors.New("imapread: no username")
	case opts.Password == nil:
		return nil, errors.New("imapread: no password source")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	r := &Reader{
		opts:           opts,
		log:            logger.With("account", opts.Account),
		maxConns:       defaultMaxConns,
		idleTimeout:    defaultIdleTimeout,
		commandTimeout: defaultCommandTimeout,
		dialTimeout:    defaultDialTimeout,
		logins:         new(logins),
	}
	r.slots = make(chan struct{}, r.maxConns)
	return r, nil
}

// Apart returns a reader of the same mailbox that has connections of its
// own, at most conns at a time. Work given to one of the two never waits
// for a connection that the other is using. They share what they know
// about logging in, so that a login the server refuses is not tried twice
// as often for there being two of them. Each is closed for itself.
func (r *Reader) Apart(conns int) *Reader {
	conns = max(conns, 1)
	return &Reader{
		opts:           r.opts,
		log:            r.log,
		maxConns:       conns,
		idleTimeout:    r.idleTimeout,
		commandTimeout: r.commandTimeout,
		dialTimeout:    r.dialTimeout,
		slots:          make(chan struct{}, conns),
		logins:         r.logins,
	}
}

// ErrClosed is returned once the reader has been closed.
var ErrClosed = errors.New("imapread: the reader is closed")

// Close logs out of every connection that is not in use, and makes the
// reader refuse further work. Connections in use are closed when they are
// handed back.
func (r *Reader) Close() {
	r.mu.Lock()
	r.closed = true
	idle := r.idle
	r.idle = nil
	r.mu.Unlock()
	for _, c := range idle {
		c.Logout()
		c.Close()
	}
}

// with runs fn on a connection. A connection that was kept from earlier
// work may have been dropped by the server in the meantime; if fn fails
// because of that, it is run once more on a new connection. That is only
// right for work that can be done twice without harm, which reading can;
// changes go through once.
func (r *Reader) with(ctx context.Context, fn func(*conn) error) error {
	for attempt := 0; ; attempt++ {
		c, reused, err := r.get(ctx)
		if err != nil {
			return err
		}
		err = fn(c)
		broken := c.Closed()
		r.put(c, broken)
		if err != nil && broken && reused && attempt == 0 && ctx.Err() == nil {
			continue
		}
		return err
	}
}

// once runs fn on a connection, and never a second time. It is for
// changes to the mailbox: a command whose answer was lost may have been
// carried out all the same, and sending it again would add a message
// twice, or copy one twice.
//
// A connection kept from earlier work is therefore checked first, with a
// command that changes nothing. One that the server has dropped in the
// meantime then costs a new connection and not the change.
func (r *Reader) once(ctx context.Context, fn func(*conn) error) error {
	for {
		c, reused, err := r.get(ctx)
		if err != nil {
			return err
		}
		if reused {
			err := c.Do("checking the connection", func() error { return c.Client.Noop().Wait() })
			if err != nil {
				// Every kept connection that fails the check is thrown
				// away, so this comes to an end with a new one.
				r.put(c, true)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
		}
		err = fn(c)
		r.put(c, c.Closed())
		return err
	}
}

// get hands out a connection: a kept one if there is one, a new one
// otherwise. It waits while every connection is in use.
func (r *Reader) get(ctx context.Context) (c *conn, reused bool, err error) {
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	defer func() {
		if err != nil {
			<-r.slots
		}
	}()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, false, ErrClosed
	}
	var stale []*conn
	for len(r.idle) > 0 {
		last := r.idle[len(r.idle)-1]
		r.idle = r.idle[:len(r.idle)-1]
		if last.Closed() || time.Since(last.lastUsed) > r.idleTimeout {
			stale = append(stale, last)
			continue
		}
		c = last
		break
	}
	r.mu.Unlock()
	for _, s := range stale {
		s.Close()
	}
	if c != nil {
		return c, true, nil
	}
	c, err = r.dial(ctx)
	return c, false, err
}

// put hands a connection back. A broken one is closed, as is any kept
// connection that has been unused for too long. Those are closed without
// logging out, which over a dead connection would wait for the time limit.
func (r *Reader) put(c *conn, broken bool) {
	defer func() { <-r.slots }()
	r.mu.Lock()
	if broken || r.closed {
		r.mu.Unlock()
		c.Close()
		return
	}
	c.lastUsed = time.Now()
	r.idle = append(r.idle, c)
	var stale []*conn
	keep := r.idle[:0]
	for _, k := range r.idle {
		if time.Since(k.lastUsed) > r.idleTimeout {
			stale = append(stale, k)
		} else {
			keep = append(keep, k)
		}
	}
	r.idle = keep
	r.mu.Unlock()
	for _, s := range stale {
		s.Close()
	}
}

// dial opens and logs in a new connection, unless a recent login was
// refused.
func (r *Reader) dial(ctx context.Context) (*conn, error) {
	r.logins.mu.Lock()
	if time.Now().Before(r.logins.quietTill) {
		err := r.logins.refused
		r.logins.mu.Unlock()
		return nil, fmt.Errorf("not logging in again yet after a refusal: %w", err)
	}
	r.logins.mu.Unlock()

	password, err := r.opts.Password()
	if err != nil {
		return nil, imapconn.Persistent(fmt.Errorf("reading the password: %w", err))
	}
	ic, err := imapconn.Dial(ctx, imapconn.Options{
		Addr:           r.opts.Addr,
		DialTimeout:    r.dialTimeout,
		CommandTimeout: r.commandTimeout,
		Handler:        &imapclient.UnilateralDataHandler{},
		WordDecoder:    &mime.WordDecoder{},
		TLSConfig:      r.opts.TLSConfig,
	})
	if err != nil {
		return nil, err
	}
	if err := ic.Login(r.opts.Username, password); err != nil {
		ic.Close()
		var refused *imapconn.ServerError
		if imapconn.IsPersistent(err) && errors.As(err, &refused) {
			r.refusal(err)
			if refused.Text != "" {
				r.log.Debug("server response", "text", refused.Text)
			}
		}
		return nil, err
	}
	caps, err := ic.Caps()
	if err != nil {
		ic.Close()
		return nil, err
	}
	// A login that worked ends the pause as well as the count. It may have
	// been under way when another was refused, on a password that has been
	// put right since, and would otherwise leave every later one waiting
	// out a pause for nothing.
	r.logins.mu.Lock()
	r.logins.refusals, r.logins.refused, r.logins.quietTill = 0, nil, time.Time{}
	r.logins.mu.Unlock()
	return &conn{Conn: ic, caps: caps}, nil
}

// refusal notes a refused login and works out how long to wait before the
// next one.
func (r *Reader) refusal(err error) {
	l := r.logins
	l.mu.Lock()
	defer l.mu.Unlock()
	wait := loginBackoffMin
	for i := 0; i < l.refusals && wait < loginBackoffMax; i++ {
		wait *= 2
	}
	wait = min(wait, loginBackoffMax)
	l.refusals++
	l.refused = err
	l.quietTill = time.Now().Add(wait)
	r.log.Error("the server refused the login for reading the mailbox", "error", err, "retry_in", wait.String())
}
