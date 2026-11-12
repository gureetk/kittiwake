// Package imapwatch watches IMAP folders and reports new mail.
//
// A Watcher holds one connection to one folder and keeps it in IDLE, so the
// server announces mail as it arrives. It refreshes IDLE on a timer, and when
// the connection is lost it reconnects with backoff and reports whatever
// arrived in the meantime. It opens the folder read-only and never changes
// the mailbox.
package imapwatch

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/emersion/go-imap/v2"
)

// Timing defaults.
const (
	// defaultIdleRefresh is how long one IDLE lasts before it is ended and
	// started again. Servers drop a connection that idles for about half an
	// hour, and the refresh doubles as a check that the connection still
	// works and that no announcement was missed.
	defaultIdleRefresh = 10 * time.Minute

	// defaultCommandTimeout is how long the server may take to answer.
	defaultCommandTimeout = 30 * time.Second

	// defaultDialTimeout covers connecting and the TLS handshake.
	defaultDialTimeout = 30 * time.Second

	// defaultShutdownGrace is how long a session may spend logging out
	// before the connection is cut.
	defaultShutdownGrace = 3 * time.Second
)

// Kind says what an Event reports.
type Kind int

const (
	// NewMail reports messages that have arrived in the folder.
	NewMail Kind = iota

	// Resync reports that the watcher has started from the folder as it is
	// now and cannot say what arrived before. That is the case when it
	// first opens a folder, and when the server has renumbered one. Mail
	// may have come in unnoticed, so whoever depends on the watcher should
	// look for itself.
	Resync
)

// Event reports a change in a watched folder.
type Event struct {
	Kind    Kind
	Account string
	Folder  string

	// UIDValidity identifies the generation of the folder the UIDs belong
	// to. UIDs from different generations cannot be compared.
	UIDValidity uint32

	// UIDs lists the new messages, oldest first. It is empty for a Resync
	// and never empty for NewMail.
	UIDs []uint32
}

// Options configures a Watcher.
type Options struct {
	// Account labels log lines and events. It is not sent to the server.
	Account string

	// Addr is the server as host:port. TLS starts with the first byte.
	Addr string

	// Username is the login name.
	Username string

	// Password is called before every connection attempt, so a changed
	// secret is picked up without a restart.
	Password func() (string, error)

	// Folder is the folder to watch.
	Folder string

	// OnEvent is called with each event, on the watcher's own goroutine.
	// The folder is not checked again until it returns.
	OnEvent func(Event)

	// Logger receives connection and error messages. They carry the account
	// label, the folder and message counts, and never mail content,
	// addresses or secrets. The one piece of outside text is the server's
	// explanation for refusing a command, which is logged at debug level
	// only. Logger defaults to slog.Default.
	Logger *slog.Logger

	// TLSConfig replaces the default TLS settings. It exists for tests,
	// which have to trust a throwaway certificate.
	TLSConfig *tls.Config
}

// A Watcher watches one folder of one account.
type Watcher struct {
	opts Options
	host string
	log  *slog.Logger

	idleRefresh    time.Duration
	commandTimeout time.Duration
	dialTimeout    time.Duration
	shutdownGrace  time.Duration
	batch          int // the most UIDs one event may carry
	retry          retryPolicy

	// What is known about the folder. It outlives any one connection, which
	// is how mail that arrives during an outage is still noticed afterwards.
	// Only the goroutine in Run touches it.
	primed      bool
	uidValidity uint32
	lastUID     imap.UID // the highest UID seen so far; anything above is new
}

// New checks opts and returns a Watcher. Nothing connects until Run.
func New(opts Options) (*Watcher, error) {
	host, _, err := net.SplitHostPort(opts.Addr)
	switch {
	case err != nil || host == "":
		return nil, fmt.Errorf("imapwatch: address %q is not host:port", opts.Addr)
	case opts.Username == "":
		return nil, errors.New("imapwatch: no username")
	case opts.Password == nil:
		return nil, errors.New("imapwatch: no password source")
	case opts.Folder == "":
		return nil, errors.New("imapwatch: no folder")
	case opts.OnEvent == nil:
		return nil, errors.New("imapwatch: no event handler")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Watcher{
		opts:           opts,
		host:           host,
		log:            logger.With("account", opts.Account, "folder", opts.Folder),
		idleRefresh:    defaultIdleRefresh,
		commandTimeout: defaultCommandTimeout,
		dialTimeout:    defaultDialTimeout,
		shutdownGrace:  defaultShutdownGrace,
		batch:          maxBatch,
		retry:          defaultRetry,
	}, nil
}

// Run watches the folder until ctx is cancelled, and returns only then.
// Every failure is logged and followed by another attempt. Run is meant to
// be called once.
func (w *Watcher) Run(ctx context.Context) {
	state := retryState{policy: w.retry}
	for {
		uptime, err := w.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("the connection ended")
		}

		delay := state.next(isPersistent(err), uptime)
		w.logFailure(err, uptime, delay)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (w *Watcher) logFailure(err error, uptime, delay time.Duration) {
	retryIn := delay.Round(100 * time.Millisecond).String()
	switch {
	case isPersistent(err):
		w.log.Error("cannot watch the folder", "error", err, "retry_in", retryIn)
	case uptime > 0:
		w.log.Warn("connection lost", "error", err, "uptime", uptime.Round(time.Second).String(), "retry_in", retryIn)
	default:
		w.log.Warn("connection failed", "error", err, "retry_in", retryIn)
	}

	// The server's own wording can help with a refused login, but it is free
	// text that may name the mailbox, so it stays out of normal logs.
	var refused *serverError
	if errors.As(err, &refused) && refused.text != "" {
		w.log.Debug("server response", "text", refused.text)
	}
}

// emit hands an event to the handler.
func (w *Watcher) emit(kind Kind, uids []uint32) {
	w.opts.OnEvent(Event{
		Kind:        kind,
		Account:     w.opts.Account,
		Folder:      w.opts.Folder,
		UIDValidity: w.uidValidity,
		UIDs:        uids,
	})
}
