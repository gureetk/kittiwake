// Package imapconn opens connections to an IMAP server the way every part
// of Kittiwake does: TLS from the first byte, with the server's certificate
// checked before anything is sent; a login with PLAIN where offered and
// LOGIN otherwise; and a time limit on every exchange, which the client
// library does not set by itself.
//
// It also sorts failures into those worth retrying soon and those that will
// not fix themselves, and keeps the server's own wording out of error
// messages, since that wording can name the mailbox.
package imapconn

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
)

// Options says how to connect.
type Options struct {
	// Addr is the server as host:port. TLS starts with the first byte.
	Addr string

	// DialTimeout covers connecting and the TLS handshake, and
	// CommandTimeout each exchange after that.
	DialTimeout    time.Duration
	CommandTimeout time.Duration

	// Handler receives what the server volunteers between answers. It may
	// be nil.
	Handler *imapclient.UnilateralDataHandler

	// WordDecoder decodes MIME words in envelopes. It may be nil.
	WordDecoder *mime.WordDecoder

	// TLSConfig replaces the default TLS settings. It exists for tests,
	// which have to trust a throwaway certificate.
	TLSConfig *tls.Config
}

// Conn is one connection to the server.
type Conn struct {
	// Client is the IMAP client on the connection. Every exchange with it
	// goes through Do, so that a silent server cannot hold anything up.
	Client *imapclient.Client

	conn    net.Conn
	timeout time.Duration

	// spoiled is set once the connection must not be used again: it was
	// cut, or an exchange on it ended in something other than an answer
	// from the server, which leaves no telling what the server expects
	// next.
	spoiled atomic.Bool
}

// Dial connects and completes the TLS handshake, so that nothing, the
// password least of all, is ever sent to a server that has not proved who
// it is.
func Dial(ctx context.Context, opts Options) (*Conn, error) {
	host, _, err := net.SplitHostPort(opts.Addr)
	if err != nil || host == "" {
		return nil, Persistent(fmt.Errorf("address %q is not host:port", opts.Addr))
	}
	cfg := &tls.Config{}
	if opts.TLSConfig != nil {
		cfg = opts.TLSConfig.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	if cfg.NextProtos == nil {
		cfg.NextProtos = []string{"imap"}
	}

	dialCtx, cancel := context.WithTimeout(ctx, opts.DialTimeout)
	defer cancel()
	dialer := tls.Dialer{Config: cfg}
	conn, err := dialer.DialContext(dialCtx, "tcp", opts.Addr)
	if err != nil {
		var notTLS tls.RecordHeaderError
		if errors.As(err, &notTLS) {
			return nil, Persistent(fmt.Errorf("%s did not answer with TLS; Kittiwake needs a port that starts with TLS, usually 993", opts.Addr))
		}
		return nil, fmt.Errorf("connecting: %w", err)
	}
	c := &Conn{conn: conn, timeout: opts.CommandTimeout}
	c.Client = imapclient.New(conn, &imapclient.Options{
		UnilateralDataHandler: opts.Handler,
		WordDecoder:           opts.WordDecoder,
	})
	return c, nil
}

// Login waits for the server's greeting and authenticates.
func (c *Conn) Login(username, password string) error {
	if err := c.Do("waiting for the greeting", c.Client.WaitGreeting); err != nil {
		return err
	}
	if c.Client.State() == imap.ConnStateAuthenticated {
		return nil // the server already knows who is connecting
	}

	caps, err := c.Caps()
	if err != nil {
		return err
	}
	switch {
	case caps.Has(imap.AuthCap(sasl.Plain)):
		return c.Do("logging in", func() error {
			return c.Client.Authenticate(sasl.NewPlainClient("", username, password))
		})
	case !caps.Has(imap.CapLoginDisabled):
		return c.Do("logging in", func() error {
			return c.Client.Login(username, password).Wait()
		})
	default:
		return Persistent(errors.New("the server offers no way to log in that Kittiwake supports (PLAIN or LOGIN)"))
	}
}

// Caps returns the server's capabilities, asking for them if need be.
func (c *Conn) Caps() (imap.CapSet, error) {
	var caps imap.CapSet
	err := c.Do("reading the server's capabilities", func() error {
		if caps = c.Client.Caps(); caps == nil {
			return errors.New("the server did not list any")
		}
		return nil
	})
	return caps, err
}

// Logout logs out if the connection is still up. It is a courtesy to the
// server, and nothing depends on it working.
func (c *Conn) Logout() {
	if c.Closed() {
		return
	}
	_ = c.Do("logging out", c.Client.Logout().Wait)
}

// Close closes the connection.
func (c *Conn) Close() error { return c.Client.Close() }

// Cut closes the connection beneath the client, as a network failure would.
// A call waiting on the server then fails at once.
func (c *Conn) Cut() {
	c.spoiled.Store(true)
	c.conn.Close()
}

// Closed reports whether the connection has ended, or must not be used
// again.
func (c *Conn) Closed() bool {
	if c.spoiled.Load() {
		return true
	}
	select {
	case <-c.Client.Closed():
		return true
	default:
		return false
	}
}

// Do runs one exchange with the server under the time limit. The client
// library waits without limit for an answer that never starts, so when time
// runs out Do closes the connection, which makes the pending call fail.
//
// An exchange that ends in anything but the server's answer, be it OK, NO
// or BAD, leaves no telling what the server expects next, so the connection
// is cut and Closed reports true from then on.
func (c *Conn) Do(action string, fn func() error) error {
	return c.DoMoving(action, func(func(time.Duration)) error { return fn() })
}

// DoMoving is Do for an exchange that moves a lot of data, such as adding a
// message or listing a large folder. fn calls more whenever some of it has
// gone through, with how long the rest may take from then on, so that a
// slow line is not cut off while it is still moving.
func (c *Conn) DoMoving(action string, fn func(more func(time.Duration)) error) error {
	var timedOut atomic.Bool
	limit := c.timeout
	watchdog := time.AfterFunc(limit, func() {
		timedOut.Store(true)
		c.Cut()
	})
	err := fn(func(d time.Duration) {
		// A watchdog that has gone off stays gone off: Stop reports false,
		// and Reset is not reached.
		if watchdog.Stop() {
			limit = d
			watchdog.Reset(d)
		}
	})
	watchdog.Stop()
	if timedOut.Load() {
		return fmt.Errorf("%w within %s while %s", ErrNoAnswer, limit, action)
	}
	if err == nil {
		return nil
	}

	var refused *imap.Error
	switch {
	case errors.As(err, &refused):
		answer := &ServerError{Action: action, Kind: refused.Type, Code: refused.Code, Text: refused.Text}
		// NO and BAD mean the server understood and declined. Asking again
		// straight away will not change that, unless it says the cause is
		// temporary.
		if refused.Type != imap.StatusResponseTypeBye && refused.Code != imap.ResponseCodeUnavailable {
			return Persistent(answer)
		}
		return answer
	case c.gone():
		return c.lost()
	default:
		c.Cut()
		return fmt.Errorf("%s: %w", action, err)
	}
}

// ErrNoAnswer starts the error for a server that took too long to answer.
var ErrNoAnswer = errors.New("no answer from the server")

// gone reports whether the connection has ended. An exchange can fail an
// instant before the client library marks its connection as closed, so gone
// allows a moment for that.
func (c *Conn) gone() bool {
	select {
	case <-c.Client.Closed():
		return true
	case <-time.After(time.Second):
		return false
	}
}

// lost says why the connection ended. The client library only reveals the
// reason when it is closed.
func (c *Conn) lost() error {
	if err := c.Client.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("connection lost: %w", err)
	}
	return errors.New("the server closed the connection")
}

// ServerError is the server refusing a command. Its message leaves out the
// server's free-text explanation, Text, which is for the debug log only.
type ServerError struct {
	Action string
	Kind   imap.StatusResponseType
	Code   imap.ResponseCode
	Text   string
}

func (e *ServerError) Error() string {
	answer := string(e.Kind)
	if e.Code != "" {
		answer += " [" + string(e.Code) + "]"
	}
	return fmt.Sprintf("the server answered %s while %s", answer, e.Action)
}

// persistentError marks a failure that reconnecting will not fix by itself.
type persistentError struct{ err error }

func (e *persistentError) Error() string { return e.err.Error() }
func (e *persistentError) Unwrap() error { return e.err }

// Persistent marks err as a failure that reconnecting will not fix by
// itself, such as a rejected password.
func Persistent(err error) error { return &persistentError{err} }

// IsPersistent reports whether err was marked with Persistent.
func IsPersistent(err error) bool {
	var p *persistentError
	return errors.As(err, &p)
}
