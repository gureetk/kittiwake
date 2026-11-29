// Package notify sends notifications about new mail to an ntfy server, for
// the ntfy app on a phone to show.
//
// How much a notification says is a setting. By default it says only that
// mail has arrived, so that nothing of a message reaches the push server or
// the lock screen unless that is asked for.
//
// A Notifier queues what it is told about and sends it from a goroutine of
// its own, so that a slow push server never holds up whoever watches for
// mail. Mail that arrives in bulk is announced with one notification saying
// how much there is.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gureetk/kittiwake/internal/push"
)

const (
	// maxDetailed is the most messages arriving together that get a
	// notification each. More than that would bury the phone, and are
	// announced by number instead.
	maxDetailed = 5

	// defaultMergeWindow is how long a notification waits for more mail to
	// arrive before it is decided what to send. Mail often arrives in twos
	// and threes.
	defaultMergeWindow = 150 * time.Millisecond

	// defaultGrace is how long, once the notifier has been told to stop,
	// notifications that are on their way or still waiting have to get
	// through.
	defaultGrace = 3 * time.Second
)

// Content says how much of a message a notification shows.
type Content int

const (
	// ContentNone shows that mail has arrived and how many messages, and
	// nothing of the messages themselves.
	ContentNone Content = iota

	// ContentSender shows who each message is from.
	ContentSender

	// ContentSenderSubject shows who each message is from and its subject.
	ContentSenderSubject
)

// ParseContent reads a content level as a configuration file spells it.
func ParseContent(s string) (Content, error) {
	switch s {
	case "none":
		return ContentNone, nil
	case "sender":
		return ContentSender, nil
	case "sender+subject":
		return ContentSenderSubject, nil
	}
	return ContentNone, errors.New(`it must be "none", "sender" or "sender+subject"`)
}

// String returns the level as a configuration file spells it.
func (c Content) String() string {
	switch c {
	case ContentSender:
		return "sender"
	case ContentSenderSubject:
		return "sender+subject"
	}
	return "none"
}

// Mail is what is known about one new message.
//
// It is mail content, which must stay out of logs. A Mail that gets printed,
// logged or written out as JSON therefore shows none of it.
type Mail struct {
	// FromName and FromAddress are the display name and the address of the
	// author. Either may be empty.
	FromName    string
	FromAddress string

	// Subject is the subject line, or empty if there is none.
	Subject string
}

// String gives nothing away. See Mail.
func (Mail) String() string { return "mail" }

// GoString gives nothing away. See Mail.
func (Mail) GoString() string { return "mail" }

// LogValue gives nothing away. See Mail.
func (Mail) LogValue() slog.Value { return slog.StringValue("mail") }

// MarshalJSON gives nothing away. See Mail.
func (Mail) MarshalJSON() ([]byte, error) { return []byte(`"mail"`), nil }

// Options configures a Notifier.
type Options struct {
	// Account labels log lines.
	Account string

	// Address returns the address of the topic to publish to, such as
	// https://ntfy.example.org/mail. It is called before each notification,
	// so a changed address is picked up without a restart.
	//
	// On a server that lets anyone subscribe, whoever knows the address can
	// read the notifications. It is therefore treated as a secret: of the
	// address, a log line shows the host at most, and the errors this
	// function returns must not show more either.
	Address func() (string, error)

	// Token returns the access token to publish with. It is called before
	// each notification as well. Nil means the server asks for none.
	Token func() (string, error)

	// Content says how much of a message a notification shows.
	Content Content

	// Sender delivers the notifications.
	Sender *push.Sender

	// Logger receives one line per notification, which says how many
	// messages it was about and nothing else. What a push server answers to
	// a notification it turns down goes to the debug log, but only if the
	// notification showed nothing of a message, since the answer may repeat
	// what it was sent. Logger defaults to slog.Default.
	Logger *slog.Logger

	// MergeWindow replaces the default. Zero keeps it. Tests shorten it.
	MergeWindow time.Duration
}

// A Notifier sends the notifications for one account.
type Notifier struct {
	opts        Options
	log         *slog.Logger
	mergeWindow time.Duration
	grace       time.Duration

	// work holds at most one request to look at the queue.
	work chan struct{}

	mu      sync.Mutex
	waiting []note // notifications about single messages, oldest first
	others  int    // further messages waiting, known only by their number
}

// note is one notification.
type note struct {
	title    string
	text     string
	messages int  // how many messages it announces
	private  bool // whether it shows anything of a message
}

// New checks opts and returns a Notifier. Nothing is sent until Run.
func New(opts Options) (*Notifier, error) {
	switch {
	case opts.Address == nil:
		return nil, errors.New("notify: no address source")
	case opts.Sender == nil:
		return nil, errors.New("notify: no sender")
	case opts.Content < ContentNone || opts.Content > ContentSenderSubject:
		return nil, errors.New("notify: unknown content level")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	n := &Notifier{
		opts:        opts,
		log:         logger.With("account", opts.Account),
		mergeWindow: defaultMergeWindow,
		grace:       defaultGrace,
		work:        make(chan struct{}, 1),
	}
	if opts.MergeWindow > 0 {
		n.mergeWindow = opts.MergeWindow
	}
	return n, nil
}

// Details returns how many messages arriving together the notifier can use
// a description of. It is zero if notifications show nothing of a message,
// and there is then no reason to read anything of one.
func (n *Notifier) Details() int {
	if n.opts.Content == ContentNone {
		return 0
	}
	return maxDetailed
}

// Check reports whether a notification could be sent as things stand: the
// address and the token can be read and are of the right form, and the
// address is on a host that may be posted to. It sends nothing. Called at
// start-up, it shows a mistake before the first mail arrives.
func (n *Notifier) Check() error {
	_, err := n.message(note{})
	return err
}

// Add queues notifications for count new messages. mails describes them as
// far as they are known, and may be shorter than count or empty: a message
// nothing is known about is announced as one more message.
//
// Add returns at once and may be called from any goroutine.
func (n *Notifier) Add(count int, mails []Mail) {
	count = max(count, len(mails))
	if count <= 0 {
		return
	}

	n.mu.Lock()
	n.others += count
	for _, m := range mails {
		if nt, ok := n.describe(m); ok {
			n.waiting = append(n.waiting, nt)
			n.others--
		}
	}
	// Once there is more waiting than gets a notification each, it will all
	// be announced by number, and the descriptions are of no more use.
	if len(n.waiting)+n.others > maxDetailed {
		n.others += len(n.waiting)
		n.waiting = nil
	}
	n.mu.Unlock()

	select {
	case n.work <- struct{}{}:
	default: // the queue is about to be looked at anyway
	}
}

// describe returns the notification for one message, if enough is known
// about it for the configured content level to say more than that it
// arrived.
func (n *Notifier) describe(m Mail) (note, bool) {
	if n.opts.Content == ContentNone {
		return note{}, false
	}
	from := clean(m.FromName, maxTitle)
	if from == "" {
		from = clean(m.FromAddress, maxTitle)
	}
	var subject string
	if n.opts.Content == ContentSenderSubject {
		subject = clean(m.Subject, maxText)
	}

	nt := note{title: from, text: subject, messages: 1, private: true}
	switch {
	case from == "" && subject == "":
		return note{}, false
	case from == "":
		nt.title = titleNewMail
	case subject == "":
		nt.text = textNewMail
	}
	return nt, true
}

// take empties the queue and returns the notifications to send for it.
func (n *Notifier) take() []note {
	n.mu.Lock()
	notes, others := n.waiting, n.others
	n.waiting, n.others = nil, 0
	n.mu.Unlock()

	if others > 0 {
		notes = append(notes, note{title: titleNewMail, text: countText(others), messages: others})
	}
	return notes
}

// Run sends notifications as they are asked for, until ctx is cancelled.
//
// A notification that is on its way at that moment is left to arrive: cut
// off and sent again, it could reach the phone twice. Those still waiting
// are sent as well. All of that gets a few seconds, and then Run gives up
// on what is left and returns.
func (n *Notifier) Run(ctx context.Context) {
	sending, giveUp := context.WithCancel(context.Background())
	defer giveUp()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(n.grace, giveUp) })
	defer stop()

	for {
		select {
		case <-ctx.Done():
			n.sendWaiting(sending)
			return
		case <-n.work:
		}

		timer := time.NewTimer(n.mergeWindow)
		select {
		case <-ctx.Done():
			timer.Stop()
			n.sendWaiting(sending)
			return
		case <-timer.C:
		}
		n.sendWaiting(sending)
	}
}

// sendWaiting empties the queue and sends the notifications for it.
func (n *Notifier) sendWaiting(ctx context.Context) {
	for _, nt := range n.take() {
		n.dropped(nt, n.send(ctx, nt))
	}
}

// send delivers one notification, trying again as the sender sees fit.
func (n *Notifier) send(ctx context.Context, nt note) error {
	msg, err := n.message(nt)
	if err != nil {
		return err
	}
	err = n.opts.Sender.Send(ctx, msg, func(err error, wait time.Duration) {
		n.log.Warn("notification not delivered, trying again", "error", err, "retry_in", wait.Round(100*time.Millisecond).String())
		n.logDetail(nt, err)
	})
	if err == nil {
		n.log.Info("notification sent", "messages", nt.messages)
	}
	return err
}

// message builds the request that publishes a notification.
//
// The notification travels as a JSON document posted to the server itself,
// with the topic named inside. That keeps text in any language intact, where
// the other way of publishing would have to squeeze it into HTTP headers.
func (n *Notifier) message(nt note) (push.Message, error) {
	address, err := n.opts.Address()
	if err != nil {
		return push.Message{}, fmt.Errorf("reading the notification address: %w", err)
	}
	target, err := ParseAddress(address)
	if err != nil {
		return push.Message{}, fmt.Errorf("the notification address cannot be used: %w", err)
	}
	if err := n.opts.Sender.Check(target.Server); err != nil {
		return push.Message{}, fmt.Errorf("the notification address cannot be used: %w", err)
	}

	msg := push.Message{
		URL:         target.Server,
		ContentType: "application/json",
		// A push server that is set up to hand messages on to Google's
		// Firebase would pass on the text of the notification with them.
		// Mail does not belong there, so the server is asked to deliver
		// only through its own connection to the phone.
		Header: http.Header{"X-Firebase": {"no"}},
		// If the server's answer to a failed request repeats any of these,
		// the answer is not kept. See push.Message.
		Secrets: []string{target.Topic, nt.title, nt.text},
	}
	if n.opts.Token != nil {
		token, err := n.opts.Token()
		if err != nil {
			return push.Message{}, fmt.Errorf("reading the notification token: %w", err)
		}
		if err := CheckToken(token); err != nil {
			return push.Message{}, fmt.Errorf("the notification token cannot be used: %w", err)
		}
		msg.Header.Set("Authorization", "Bearer "+token)
		msg.Secrets = append(msg.Secrets, token)
	}

	msg.Body, err = json.Marshal(struct {
		Topic   string `json:"topic"`
		Title   string `json:"title"`
		Message string `json:"message"`
	}{target.Topic, nt.title, nt.text})
	if err != nil {
		return push.Message{}, err
	}
	return msg, nil
}

// dropped logs a notification that was given up on. It does nothing for a
// nil error.
func (n *Notifier) dropped(nt note, err error) {
	if err == nil {
		return
	}
	text := "notification dropped"
	var failure *push.Error
	if errors.As(err, &failure) {
		switch {
		case failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden:
			text += ": the push server turned it down, so check the token and that it may publish to the topic"
		case failure.Gone:
			text += ": the push server does not know the address, so check that it is the address of a topic on an ntfy server"
		}
	}
	n.log.Error(text, "error", err, "messages", nt.messages)
	n.logDetail(nt, err)
}

// logDetail records what the push server said about a failure. It is text
// from outside, so it only goes to the debug log.
//
// It does not go there either for a notification that showed something of a
// message. A server may answer with what it was sent, in whole or in part
// and encoded in ways that are hard to recognise, and mail content must not
// reach a log by that route. The status in the error still says what kind
// of failure it was.
func (n *Notifier) logDetail(nt note, err error) {
	var failure *push.Error
	if !nt.private && errors.As(err, &failure) && failure.Detail != "" {
		n.log.Debug("push server response", "text", failure.Detail)
	}
}
