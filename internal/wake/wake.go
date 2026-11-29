// Package wake sends wake signals: small pushes that carry no information
// and tell a mail app to go and check its mailbox.
//
// A signal says nothing about the mail that caused it, so one signal covers
// any number of messages. A Waker therefore merges requests that come close
// together, and keeps signals far enough apart for the app to finish what
// the previous one started.
package wake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gureetk/kittiwake/internal/push"
)

const (
	// defaultMergeWindow is how long a signal waits for more requests to
	// join it. Mail often arrives in twos and threes.
	defaultMergeWindow = 150 * time.Millisecond

	// defaultMinGap is the least time between two signals. A mail app that
	// is already checking its mailbox when a signal arrives tends to ignore
	// that signal, so one sent right behind another can be lost together
	// with the mail it was for. The gap gives the app time to finish.
	defaultMinGap = 10 * time.Second

	// maxHold bounds how long a push server's request to be left alone is
	// honoured.
	maxHold = 10 * time.Minute

	// ttl is how long the push server is asked to keep a signal for a phone
	// that is offline.
	ttl = 24 * time.Hour

	// flushTimeout bounds the last signal, sent while shutting down.
	flushTimeout = 3 * time.Second
)

// payload is the whole content of a signal. UnifiedPush does not allow an
// empty message, and the app needs nothing but the fact that one arrived.
var payload = []byte("wake")

// Options configures a Waker.
type Options struct {
	// Account labels log lines.
	Account string

	// Address returns where to post a signal. It is called before each one,
	// so a changed address is picked up without a restart. The address is a
	// secret, and its errors must not contain it.
	Address func() (string, error)

	// Sender delivers the signals.
	Sender *push.Sender

	// Logger receives one line per signal. It defaults to slog.Default.
	Logger *slog.Logger

	// MergeWindow and MinGap replace the default timing. Zero keeps the
	// default. Tests shorten them.
	MergeWindow time.Duration
	MinGap      time.Duration
}

// A Waker sends the wake signals for one account.
type Waker struct {
	opts        Options
	log         *slog.Logger
	mergeWindow time.Duration
	minGap      time.Duration

	// pending holds at most one request: any number of them come to the
	// same signal.
	pending chan struct{}
}

// New checks opts and returns a Waker. Nothing is sent until Run.
func New(opts Options) (*Waker, error) {
	switch {
	case opts.Address == nil:
		return nil, errors.New("wake: no address source")
	case opts.Sender == nil:
		return nil, errors.New("wake: no sender")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	w := &Waker{
		opts:        opts,
		log:         logger.With("account", opts.Account),
		mergeWindow: defaultMergeWindow,
		minGap:      defaultMinGap,
		pending:     make(chan struct{}, 1),
	}
	if opts.MergeWindow > 0 {
		w.mergeWindow = opts.MergeWindow
	}
	if opts.MinGap > 0 {
		w.minGap = opts.MinGap
	}
	return w, nil
}

// Trigger asks for a wake signal. It returns at once and may be called from
// any goroutine.
func (w *Waker) Trigger() {
	select {
	case w.pending <- struct{}{}:
	default: // one is already owed, and it will cover this request too
	}
}

// Run sends signals as they are asked for, until ctx is cancelled. A signal
// that is still owed at that moment gets one last attempt before Run
// returns.
func (w *Waker) Run(ctx context.Context) {
	var (
		last      time.Time // when the last signal went out
		holdUntil time.Time // the push server asked for quiet until then
	)
	for {
		select {
		case <-ctx.Done():
			select {
			case <-w.pending:
				w.flush()
			default:
			}
			return
		case <-w.pending:
		}

		wait := w.mergeWindow
		if !last.IsZero() {
			wait = max(wait, w.minGap-time.Since(last))
		}
		wait = max(wait, time.Until(holdUntil))
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			w.flush()
			return
		case <-timer.C:
		}

		// Whatever was asked for while waiting is covered by the signal
		// about to go. A request that comes in from here on gets its own,
		// because the app may act on this one before that mail is there.
		select {
		case <-w.pending:
		default:
		}
		err := w.send(ctx)
		if err != nil && ctx.Err() != nil {
			w.flush() // interrupted by the shutdown, so make the one last attempt
			return
		}
		last = time.Now()
		holdUntil = last.Add(w.dropped(err))
	}
}

// flush makes a last attempt at a signal that is owed during shutdown.
func (w *Waker) flush() {
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	w.dropped(w.send(ctx))
}

// send delivers one signal, trying again as the sender sees fit.
func (w *Waker) send(ctx context.Context) error {
	address, err := w.opts.Address()
	if err != nil {
		return fmt.Errorf("reading the wake address: %w", err)
	}
	msg := push.Message{URL: address, Body: payload, ContentType: "text/plain", TTL: ttl}
	err = w.opts.Sender.Send(ctx, msg, func(err error, wait time.Duration) {
		w.log.Warn("wake signal not delivered, trying again", "error", err, "retry_in", wait.Round(100*time.Millisecond).String())
		w.logDetail(err)
	})
	if err == nil {
		w.log.Info("wake signal sent")
	}
	return err
}

// dropped logs a signal that was given up on, and returns how long the push
// server asked to be left alone. It does nothing for a nil error.
func (w *Waker) dropped(err error) (hold time.Duration) {
	if err == nil {
		return 0
	}
	var failure *push.Error
	if errors.As(err, &failure) {
		hold = min(failure.RetryAfter, maxHold)
	}
	if failure != nil && failure.Gone {
		w.log.Error("wake signal dropped: the address is no longer in use, copy the current one from the mail app", "error", err)
	} else {
		w.log.Error("wake signal dropped", "error", err)
	}
	w.logDetail(err)
	return hold
}

// logDetail records what the push server said about a failure. It is text
// from outside, so it only goes to the debug log.
func (w *Waker) logDetail(err error) {
	var failure *push.Error
	if errors.As(err, &failure) && failure.Detail != "" {
		w.log.Debug("push server response", "text", failure.Detail)
	}
}
