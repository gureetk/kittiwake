// Package jmappush tells JMAP clients when something has changed (RFC
// 8620, section 7): by push subscriptions, where a client gives an address
// and the server posts a short message there whenever the state of
// something the client wants to hear about moves on, and by the event
// source, a stream of the same messages for a client that keeps a
// connection open.
//
// Messages go out through the push sender, so only to allowed hosts, and
// are encrypted to the client's keys (RFC 8291). The address and keys are
// secrets: nothing here logs or returns them.
package jmappush

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/push"
	"github.com/gureetk/kittiwake/internal/store"
)

const (
	// MaxExpiry is how far ahead a subscription may expire. A client that
	// asks for later, or names no expiry, gets this, and is told so. RFC
	// 8620 asks for a limit like this where sign-in does not expire, as a
	// device password does not, and for at least 7 days, since a phone may
	// only renew its subscription when the app is opened.
	MaxExpiry = 30 * 24 * time.Hour

	// verifyWithin is how long a subscription may wait for the client to
	// send back its verification code. One not verified by then is removed.
	verifyWithin = time.Hour

	// defaultMerge is how long the pusher waits after a change before
	// pushing, so that the changes of one sync go out as one message.
	defaultMerge = time.Second

	// pushTTL asks the push server to keep a message this long for a
	// device that is offline. A state change older than that is no use: the
	// client looks for itself when it comes back.
	pushTTL = 24 * time.Hour

	// pruneEvery is how often expired and unverified subscriptions are
	// removed.
	pruneEvery = 10 * time.Minute

	// queuedVerifications is how many verification messages may wait to be
	// sent. Past that, a new subscription gets none, and the client tries
	// again as it does when one goes missing.
	queuedVerifications = 64

	// verifiers is how many verification messages are sent at a time. A
	// message to a push server that is slow to answer, or not there, can
	// be tried for minutes; the rest wait in the queue for their turn.
	verifiers = 4

	// maxURL is how long a subscription's address may be. Push servers'
	// addresses are a few hundred octets.
	maxURL = 4096

	// maxTypes and maxTypeName bound the types a subscription may list.
	// There are six it can hear of; names it cannot are kept, but only so
	// many.
	maxTypes    = 32
	maxTypeName = 100
)

// Options configures a Pusher.
type Options struct {
	// Server is the JMAP server to register the push subscription
	// methods on.
	Server *jmap.Server

	// Accounts are the accounts the server offers.
	Accounts []*jmap.Account

	// Sender posts the messages. Subscriptions are only accepted for
	// addresses it would post to.
	Sender *push.Sender

	// AllowPlaintext lets a client subscribe without encryption keys, and
	// get its messages unencrypted. Off, such a subscription is refused.
	AllowPlaintext bool

	// Logger defaults to slog.Default.
	Logger *slog.Logger

	// Merge replaces the wait between a change and its push. Tests shorten
	// it.
	Merge time.Duration
}

// Pusher keeps push subscriptions and posts state changes to them.
type Pusher struct {
	server    *jmap.Server
	accounts  []*jmap.Account
	sender    *push.Sender
	plaintext bool
	log       *slog.Logger
	merge     time.Duration

	verifications chan verification

	// armed holds, for each account, the channel that tells of its next
	// change. Taken in New, so that Run hears of every change made after
	// New returns.
	armed map[*jmap.Account]<-chan struct{}

	// quit ends the event streams. It is cancelled when Run's context is.
	quit context.Context
	end  context.CancelFunc

	mu      sync.Mutex
	tracked map[string]*tracked  // by subscription id
	made    uint64               // how many tracked entries have been made
	streams map[string][]*stream // the open event streams, oldest first, by account and device
	open    int                  // how many event streams are open
}

// tracked is what the pusher remembers of a verified subscription between
// messages.
type tracked struct {
	account string // the JMAP id of its account

	// last holds the states of every type as the subscription last stood:
	// told of the types it wants, and with nothing to hear of the rest.
	// Keeping them all means a change of the types it wants needs no new
	// starting point.
	last map[string]string

	busy bool // a message to it is on its way

	// made numbers the entry, so that a round that read the list of
	// subscriptions before the entry was made leaves it alone.
	made uint64
}

// verification is a verification message waiting to be sent.
type verification struct {
	account *jmap.Account
	sub     store.Subscription
}

// New registers PushSubscription/get, PushSubscription/set and the event
// source on the server and returns a Pusher, which sends nothing until
// Run.
//
// Each verified subscription is told of the changes made after New
// returns, and of none before: a client that comes back looks for itself.
func New(opts Options) (*Pusher, error) {
	switch {
	case opts.Server == nil:
		return nil, errors.New("jmappush: no server")
	case opts.Sender == nil:
		return nil, errors.New("jmappush: no push sender")
	case len(opts.Accounts) == 0:
		return nil, errors.New("jmappush: no accounts")
	}
	p := &Pusher{
		server:        opts.Server,
		accounts:      opts.Accounts,
		sender:        opts.Sender,
		plaintext:     opts.AllowPlaintext,
		log:           opts.Logger,
		merge:         opts.Merge,
		verifications: make(chan verification, queuedVerifications),
		armed:         make(map[*jmap.Account]<-chan struct{}),
		tracked:       make(map[string]*tracked),
		streams:       make(map[string][]*stream),
	}
	p.quit, p.end = context.WithCancel(context.Background())
	if p.log == nil {
		p.log = slog.Default()
	}
	if p.merge <= 0 {
		p.merge = defaultMerge
	}
	for _, a := range p.accounts {
		p.armed[a] = a.Index.Changed()
		if err := p.note(context.Background(), a); err != nil {
			return nil, fmt.Errorf("jmappush: account %q: %w", a.Name, err)
		}
	}
	p.server.Register("PushSubscription/get", jmap.CapCore, p.get)
	p.server.Register("PushSubscription/set", jmap.CapCore, p.set)
	p.server.HandleStream("GET "+eventsPath, p.serveEvents)
	return p, nil
}

// note records where each verified subscription of an account stands now.
func (p *Pusher) note(ctx context.Context, a *jmap.Account) error {
	states, err := a.Index.States(ctx)
	if err != nil {
		return err
	}
	subs, err := a.Index.Subscriptions(ctx, "")
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, sub := range subs {
		if sub.Verified {
			p.track(sub.ID, a, allTypes(states))
		}
	}
	return nil
}

// track starts tracking a subscription from the states given. The caller
// holds p.mu.
func (p *Pusher) track(id string, a *jmap.Account, states map[string]string) {
	p.made++
	p.tracked[id] = &tracked{account: a.ID(), last: states, made: p.made}
}

// sent is the outcome of one state change message.
type sent struct {
	account *jmap.Account
	id      string
	states  map[string]string
	err     error
}

// Run sends verification messages and state changes until ctx is
// cancelled, then waits for those on their way. Event streams stay open
// while it runs and end with it.
func (p *Pusher) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer p.end()

	changed := make(chan *jmap.Account, len(p.accounts))
	for _, a := range p.accounts {
		ch := p.armed[a]
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-ch:
				}
				// Asking again before passing it on means a change made
				// meanwhile is not missed.
				ch = a.Index.Changed()
				select {
				case <-ctx.Done():
					return
				case changed <- a:
				}
			}
		})
	}

	for range verifiers {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case v := <-p.verifications:
					p.verify(ctx, v)
				}
			}
		})
	}

	done := make(chan sent)
	round := func(a *jmap.Account) { p.round(ctx, a, done, &wg) }

	// Whatever changed since New goes out at once.
	for _, a := range p.accounts {
		round(a)
	}
	p.prune(ctx)

	pending := make(map[*jmap.Account]bool)
	var merged <-chan time.Time
	prune := time.NewTicker(pruneEvery)
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case a := <-changed:
			pending[a] = true
			if merged == nil {
				merged = time.After(p.merge)
			}
		case <-merged:
			merged = nil
			for a := range pending {
				round(a)
			}
			clear(pending)
		case s := <-done:
			p.finished(ctx, s)
			// Anything that changed while the message was on its way goes
			// out now. After a failure it waits for the next change, so
			// that a push server that is down is not asked again and again.
			if s.err == nil {
				round(s.account)
			}
		case <-prune.C:
			p.prune(ctx)
		}
	}
}

// round looks at every verified subscription of an account and sends a
// state change to each one whose states have moved since it was last told.
func (p *Pusher) round(ctx context.Context, a *jmap.Account, done chan<- sent, wg *sync.WaitGroup) {
	p.mu.Lock()
	before := p.made
	p.mu.Unlock()
	states, err := a.Index.States(ctx)
	if err != nil {
		p.logFailure(ctx, "reading the index for push failed", "account", a.Name, "error", err)
		return
	}
	subs, err := a.Index.Subscriptions(ctx, "")
	if err != nil {
		p.logFailure(ctx, "reading the push subscriptions failed", "account", a.Name, "error", err)
		return
	}

	now := time.Now()
	current := allTypes(states)
	live := make(map[string]bool, len(subs))
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, sub := range subs {
		if !sub.Verified || expired(sub, now) {
			continue
		}
		live[sub.ID] = true
		t, ok := p.tracked[sub.ID]
		if !ok {
			p.track(sub.ID, a, current)
			continue
		}
		if t.busy {
			continue
		}
		diff := wanted(changes(t.last, current), sub.Types)
		if len(diff) == 0 {
			t.last = current
			continue
		}
		t.busy = true
		wg.Go(func() {
			err := p.sendState(ctx, a, sub, diff)
			select {
			case done <- sent{account: a, id: sub.ID, states: current, err: err}:
			case <-ctx.Done():
			}
		})
	}
	// Forget the subscriptions that are gone, or no longer verified. One
	// tracked since the list was read may be newer than the list.
	for id, t := range p.tracked {
		if t.account == a.ID() && !live[id] && t.made <= before {
			delete(p.tracked, id)
		}
	}
}

// finished records the outcome of a state change message. One that did
// not arrive is not counted as told, so its changes go out again with the
// next.
func (p *Pusher) finished(ctx context.Context, s sent) {
	p.mu.Lock()
	t, ok := p.tracked[s.id]
	if ok {
		t.busy = false
		if s.err == nil {
			t.last = s.states
		}
	}
	p.mu.Unlock()
	if s.err != nil {
		p.failed(ctx, s.account, s.id, "a state change", s.err)
	}
}

// verified starts tracking a subscription the client has just verified,
// from the states as they are now.
func (p *Pusher) verified(ctx context.Context, a *jmap.Account, sub store.Subscription) {
	states, err := a.Index.States(ctx)
	if err != nil {
		p.logFailure(ctx, "reading the index for push failed", "account", a.Name, "error", err)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.tracked[sub.ID]; !ok {
		p.track(sub.ID, a, allTypes(states))
	}
}

// forget stops tracking a subscription.
func (p *Pusher) forget(id string) {
	p.mu.Lock()
	delete(p.tracked, id)
	p.mu.Unlock()
}

// prune removes expired subscriptions and those never verified.
func (p *Pusher) prune(ctx context.Context) {
	now := time.Now()
	for _, a := range p.accounts {
		n, err := a.Index.PruneSubscriptions(ctx, now, now.Add(-verifyWithin))
		if err != nil {
			p.logFailure(ctx, "removing old push subscriptions failed", "account", a.Name, "error", err)
			continue
		}
		if n > 0 {
			p.log.Info("removed push subscriptions that expired or were never verified", "account", a.Name, "count", n)
		}
	}
}

// failed logs a message that did not arrive, and removes the subscription
// if its address is gone for good.
func (p *Pusher) failed(ctx context.Context, a *jmap.Account, id, what string, err error) {
	if ctx.Err() != nil {
		return
	}
	var failure *push.Error
	if errors.As(err, &failure) && failure.Gone {
		if err := a.Index.RemoveSubscription(ctx, "", id); err != nil && !errors.Is(err, store.ErrNoSubscription) {
			p.logFailure(ctx, "removing a push subscription failed", "account", a.Name, "subscription", id, "error", err)
		}
		p.forget(id)
		p.log.Info("removed a push subscription whose address is gone", "account", a.Name, "subscription", id)
		return
	}
	p.log.Warn(what+" was not delivered", "account", a.Name, "subscription", id, "error", err)
	if failure != nil && failure.Detail != "" {
		p.log.Debug("the push server said", "subscription", id, "detail", failure.Detail)
	}
}

// logFailure logs a failure unless it comes from shutting down.
func (p *Pusher) logFailure(ctx context.Context, msg string, args ...any) {
	if ctx.Err() == nil {
		p.log.Warn(msg, args...)
	}
}

func expired(sub store.Subscription, now time.Time) bool {
	return !sub.Expires.IsZero() && !now.Before(sub.Expires)
}

// allTypes returns the types a state change can name, with their states.
func allTypes(s store.States) map[string]string {
	return map[string]string{
		"Mailbox":         s.Mailbox,
		"Email":           s.Email,
		"Thread":          s.Thread,
		"EmailDelivery":   s.EmailDelivery,
		"Identity":        s.Identity,
		"EmailSubmission": s.EmailSubmission,
	}
}

// wanted returns the states of the types a subscription wants: all of
// them for nil.
func wanted(states map[string]string, types []string) map[string]string {
	if types == nil {
		return states
	}
	out := make(map[string]string)
	for _, t := range types {
		if state, ok := states[t]; ok {
			out[t] = state
		}
	}
	return out
}

// changes returns the states in now that differ from those in before.
func changes(before, now map[string]string) map[string]string {
	out := maps.Clone(now)
	maps.DeleteFunc(out, func(t, state string) bool { return before[t] == state })
	return out
}

// newCode makes a verification code: 128 random bits.
func newCode() string {
	b := make([]byte, 16)
	rand.Read(b) // never fails, as documented
	return hex.EncodeToString(b)
}
