// Package imapwatch watches IMAP folders and reports new mail.
//
// A Watcher holds one connection to one folder and keeps it in IDLE, so the
// server announces mail as it arrives. It refreshes IDLE on a timer, and when
// the connection is lost it reconnects with backoff and reports whatever
// arrived in the meantime. It opens the folder read-only and never changes
// the mailbox.
//
// A Watcher reports that mail has arrived and nothing more, unless it is
// asked to say who the mail is from and what its subject is. See
// Options.Details.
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

	"github.com/gureetk/kittiwake/internal/imapconn"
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

	// Changed reports that the server announced a deletion or a change of
	// flags in the folder. It carries no UIDs: whoever cares has to look.
	// It is only reported when Options.Changes asks for it.
	Changed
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

	// Messages says who the new messages are from and what their subjects
	// are, oldest first. It is only filled in when Options.Details asks for
	// it, and may then still be empty or cover only some of the UIDs: a
	// server can refuse to say, and a message can be gone again before it is
	// looked at.
	Messages []Message
}

// Message is what a watcher has read of one new message.
//
// It is mail content, which must stay out of logs. A Message that gets
// printed, logged or written out as JSON, alone or as part of an Event,
// therefore shows its UID and nothing else. Code that needs the content
// reads the fields.
type Message struct {
	UID uint32

	// FromName and FromAddress are the display name and the address of the
	// message's author, the first one if it names several. Either may be
	// empty. The name is whatever the sender chose to call itself.
	FromName    string
	FromAddress string

	// Subject is the subject line, or empty if the message has none.
	//
	// A name or subject written in a character set the watcher cannot read
	// is left empty as well.
	Subject string
}

// String returns the UID alone. See Message.
func (m Message) String() string { return fmt.Sprintf("message %d", m.UID) }

// GoString returns the UID alone. See Message.
func (m Message) GoString() string { return m.String() }

// LogValue returns the UID alone. See Message.
func (m Message) LogValue() slog.Value { return slog.GroupValue(slog.Uint64("uid", uint64(m.UID))) }

// MarshalJSON returns the UID alone. See Message. Loggers that write JSON
// use it for a Message inside something else, where LogValue is not asked.
func (m Message) MarshalJSON() ([]byte, error) {
	return fmt.Appendf(nil, `{"uid":%d}`, m.UID), nil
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

	// Changes asks for Changed events, for whoever keeps an index of the
	// folder. Without it a deletion or a change of flags goes unreported,
	// as before.
	Changes bool

	// Details is the largest number of messages arriving together that the
	// watcher describes in Event.Messages. A larger batch is reported by
	// its UIDs alone.
	//
	// Zero, the default, means the watcher reads nothing of any message.
	// Otherwise it asks the server for the envelope of each new message:
	// the summary of its header that says who it is from and what it is
	// about. It never asks for the text of a message.
	Details int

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

	// undescribed is the highest UID the watcher has given up describing.
	// See session.report.
	undescribed imap.UID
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
	case opts.Details < 0:
		return nil, errors.New("imapwatch: a negative number of messages to describe")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Watcher{
		opts:           opts,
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
	var refused *imapconn.ServerError
	if errors.As(err, &refused) && refused.Text != "" {
		w.log.Debug("server response", "text", refused.Text)
	}
}

// emit hands an event to the handler.
func (w *Watcher) emit(kind Kind, uids []uint32, messages []Message) {
	w.opts.OnEvent(Event{
		Kind:        kind,
		Account:     w.opts.Account,
		Folder:      w.opts.Folder,
		UIDValidity: w.uidValidity,
		UIDs:        uids,
		Messages:    messages,
	})
}
