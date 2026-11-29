package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/push"
	"github.com/gureetk/kittiwake/internal/pushtest"
)

// patience is how long a test waits for something that should happen at
// once. It is generous so that a slow machine does not fail the tests.
const patience = 10 * time.Second

// The topic and the token must stay out of the logs.
const (
	topic = "mail-S3cretTopic"
	token = "tk_S3cretAccessToken"
)

// alice is a message with something to show at every content level.
var alice = Mail{FromName: "Alice Example", FromAddress: "alice@example.org", Subject: "Lunch on Friday?"}

// run is a notifier under test.
type run struct {
	t    *testing.T
	e    *pushtest.Endpoint
	opts Options
	n    *Notifier
	logs *lockedBuffer
	stop func()
}

// prepare sets up a notifier that publishes to a topic on e, without
// starting it. Mail is gathered over a few milliseconds, and a notification
// that fails is tried three more times without delay.
func prepare(t *testing.T, e *pushtest.Endpoint, content Content) *run {
	t.Helper()
	sender, err := push.NewSender(push.Options{
		AllowedHosts: []string{e.Host()},
		Waits:        []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
		TLSConfig:    e.TLSConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &run{t: t, e: e, logs: &lockedBuffer{}}
	r.opts = Options{
		Account:     "test",
		Address:     func() (string, error) { return e.Address("/" + topic), nil },
		Content:     content,
		Sender:      sender,
		Logger:      slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		MergeWindow: 5 * time.Millisecond,
	}
	return r
}

// start creates the notifier and runs it until the test ends or stop is
// called.
func (r *run) start() {
	r.t.Helper()
	r.create()
	r.run()
}

// create makes the notifier without running it. What is added to it now
// waits, all of it together, until run is called.
func (r *run) create() {
	r.t.Helper()
	n, err := New(r.opts)
	if err != nil {
		r.t.Fatal(err)
	}
	r.n = n
}

// run runs the notifier until the test ends or stop is called.
func (r *run) run() {
	r.t.Helper()
	n := r.n
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.Run(ctx)
	}()
	var once sync.Once
	r.stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(patience):
				r.t.Error("the notifier did not stop")
			}
		})
	}
	r.t.Cleanup(func() {
		r.stop()
		if r.t.Failed() {
			r.t.Logf("notifier log:\n%s", r.logs)
		}
	})
}

// notifying prepares and starts a notifier in one step.
func notifying(t *testing.T, content Content) *run {
	t.Helper()
	r := prepare(t, pushtest.NewEndpoint(t), content)
	r.start()
	return r
}

// requests waits until the endpoint has received n requests and returns
// them.
func (r *run) requests(n int) []pushtest.Request {
	r.t.Helper()
	deadline := time.Now().Add(patience)
	for {
		if got := r.e.Requests(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("%d of %d requests arrived", len(r.e.Requests()), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// shown is a notification as the phone would show it.
type shown struct{ Title, Text string }

// shows waits for the notifier to settle and checks that it has published
// exactly the given notifications, in that order, to the right topic.
func (r *run) shows(want ...shown) {
	r.t.Helper()
	r.requests(len(want))
	time.Sleep(50 * time.Millisecond) // long enough for one too many to turn up

	var got []shown
	for _, req := range r.e.Requests() {
		var body map[string]string
		if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
			r.t.Fatalf("the body %q is not a JSON object of strings: %v", req.Body, err)
		}
		if len(body) != 3 || body["topic"] != topic {
			r.t.Errorf("the body is %q, want a topic, a title and a message, with topic %q", req.Body, topic)
		}
		got = append(got, shown{body["title"], body["message"]})
	}
	if !reflect.DeepEqual(got, want) {
		r.t.Errorf("got notifications %q, want %q", got, want)
	}
}

// logged waits for a log line containing text.
func (r *run) logged(text string) {
	r.t.Helper()
	r.loggedTimes(text, 1)
}

// loggedTimes waits until text has been logged at least n times.
func (r *run) loggedTimes(text string, n int) {
	r.t.Helper()
	deadline := time.Now().Add(patience)
	for strings.Count(r.logs.String(), text) < n {
		if time.Now().After(deadline) {
			r.t.Fatalf("gave up waiting for %q to be logged %d times", text, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// lockedBuffer collects log output written from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPublishesToTheTopicAsNtfyExpects(t *testing.T) {
	r := notifying(t, ContentSenderSubject)
	r.n.Add(1, []Mail{alice})

	req := r.requests(1)[0]
	if req.Method != http.MethodPost || req.Path != "/" || req.Query != "" {
		t.Errorf("got %s %s?%s, want a POST to the server itself", req.Method, req.Path, req.Query)
	}
	want := `{"topic":"` + topic + `","title":"Alice Example","message":"Lunch on Friday?"}`
	if req.Body != want {
		t.Errorf("got body %s\nwant     %s", req.Body, want)
	}
	if got := req.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("got content type %q, want application/json", got)
	}
	if got := req.Header.Get("X-Firebase"); got != "no" {
		t.Errorf("got X-Firebase %q, want the server told not to pass the notification to Firebase", got)
	}
	if got := req.Header.Get("User-Agent"); got != "Kittiwake" {
		t.Errorf("got user agent %q, want Kittiwake", got)
	}
	for _, name := range []string{"Authorization", "Ttl"} {
		if got, sent := req.Header[name]; sent {
			t.Errorf("header %s was sent as %q, want it left out", name, got)
		}
	}
	r.logged("notification sent")
}

func TestShowsNothingOfAMessageByDefault(t *testing.T) {
	r := notifying(t, ContentNone)
	if n := r.n.Details(); n != 0 {
		t.Errorf("the notifier asks for %d messages to be described, want none", n)
	}

	r.n.Add(1, []Mail{alice})
	r.shows(shown{"New mail", "1 new message"})
	for _, private := range []string{"Alice", "alice", "example.org", "Lunch", "Friday"} {
		if body := r.e.Requests()[0].Body; strings.Contains(body, private) {
			t.Errorf("the notification carries %q: %s", private, body)
		}
	}
}

func TestCountsMailThatArrivesTogether(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t), ContentNone)
	r.create()
	r.n.Add(1, nil)
	r.n.Add(2, []Mail{alice})
	r.n.Add(4, nil)
	r.run()
	r.shows(shown{"New mail", "7 new messages"})
}

func TestWaitsAMomentForMoreMail(t *testing.T) {
	// Two messages a moment apart are counted together, and one that comes
	// well after them is announced by itself.
	r := prepare(t, pushtest.NewEndpoint(t), ContentNone)
	r.opts.MergeWindow = 300 * time.Millisecond
	r.start()

	begin := time.Now()
	r.n.Add(1, nil)
	time.Sleep(10 * time.Millisecond)
	r.n.Add(1, nil)
	if time.Since(begin) > 200*time.Millisecond {
		t.Skip("the machine is too slow to tell a moment from a while")
	}
	first := r.requests(1)[0]
	if waited := first.At.Sub(begin); waited < 250*time.Millisecond {
		t.Errorf("the notification went out after %s, want it to wait for more mail", waited.Round(time.Millisecond))
	}
	r.n.Add(1, nil)
	r.shows(shown{"New mail", "2 new messages"}, shown{"New mail", "1 new message"})
}

func TestShowsTheSender(t *testing.T) {
	r := notifying(t, ContentSender)
	if n := r.n.Details(); n != maxDetailed {
		t.Errorf("the notifier asks for %d messages to be described, want %d", n, maxDetailed)
	}

	r.n.Add(3, []Mail{
		alice,
		{FromAddress: "bob@example.org", Subject: "No name"},
		{FromName: " \t", FromAddress: "carol@example.org"},
	})
	r.shows(
		shown{"Alice Example", "New mail"},
		shown{"bob@example.org", "New mail"},
		shown{"carol@example.org", "New mail"},
	)
	for _, req := range r.e.Requests() {
		for _, private := range []string{"Lunch", "Friday", "No name"} {
			if strings.Contains(req.Body, private) {
				t.Errorf("a notification carries %q from a subject: %s", private, req.Body)
			}
		}
	}
}

func TestShowsSenderAndSubject(t *testing.T) {
	r := notifying(t, ContentSenderSubject)
	r.n.Add(4, []Mail{
		alice,
		{FromName: "Zoë Müller", FromAddress: "zoe@example.org", Subject: "Grüße aus Zürich 👋"},
		{FromAddress: "bob@example.org"},
		{Subject: "From nobody in particular"},
	})
	r.shows(
		shown{"Alice Example", "Lunch on Friday?"},
		shown{"Zoë Müller", "Grüße aus Zürich 👋"},
		shown{"bob@example.org", "New mail"},
		shown{"New mail", "From nobody in particular"},
	)
}

func TestAnnouncesByNumberWhatItCannotDescribe(t *testing.T) {
	// Three messages, of which one is described, one is described with
	// nothing in it, and one is not described at all.
	r := notifying(t, ContentSenderSubject)
	r.n.Add(3, []Mail{alice, {}})
	r.shows(
		shown{"Alice Example", "Lunch on Friday?"},
		shown{"New mail", "2 new messages"},
	)
}

func TestIgnoresASubjectItIsNotToShow(t *testing.T) {
	// With the sender alone to go by, a message that has only a subject is
	// one about which nothing is known.
	r := notifying(t, ContentSender)
	r.n.Add(1, []Mail{{Subject: "From nobody in particular"}})
	r.shows(shown{"New mail", "1 new message"})
}

func TestAnnouncesALotOfMailByNumber(t *testing.T) {
	var many []Mail
	for i := range maxDetailed + 1 {
		many = append(many, Mail{FromName: fmt.Sprintf("Sender %d", i), Subject: "One of many"})
	}

	t.Run("as many as get a notification each", func(t *testing.T) {
		r := notifying(t, ContentSender)
		r.n.Add(maxDetailed, many[:maxDetailed])
		var want []shown
		for i := range maxDetailed {
			want = append(want, shown{fmt.Sprintf("Sender %d", i), "New mail"})
		}
		r.shows(want...)
	})
	t.Run("one more", func(t *testing.T) {
		r := notifying(t, ContentSender)
		r.n.Add(len(many), many)
		r.shows(shown{"New mail", "6 new messages"})
	})
	t.Run("in several lots", func(t *testing.T) {
		r := prepare(t, pushtest.NewEndpoint(t), ContentSenderSubject)
		r.create()
		r.n.Add(3, many[:3])
		r.n.Add(2, nil)
		r.n.Add(3, many[3:])
		r.run()
		r.shows(shown{"New mail", "8 new messages"})
	})
	t.Run("far more than was described", func(t *testing.T) {
		r := notifying(t, ContentSenderSubject)
		r.n.Add(10000, nil)
		r.shows(shown{"New mail", "10000 new messages"})
	})
}

func TestMailThatArrivesWhileSendingIsAnnouncedAfterwards(t *testing.T) {
	// The first notification is held up at the push server. Mail keeps
	// arriving meanwhile, more of it than gets a notification each.
	e := pushtest.NewEndpoint(t)
	release := make(chan struct{})
	e.Reply(func(n int, w http.ResponseWriter) {
		if n == 1 {
			<-release
		}
		w.WriteHeader(http.StatusOK)
	})
	r := prepare(t, e, ContentSender)
	r.start()

	r.n.Add(1, []Mail{alice})
	r.requests(1)
	for i := range 2 * maxDetailed {
		r.n.Add(1, []Mail{{FromName: fmt.Sprintf("Sender %d", i)}})
	}
	close(release)
	r.shows(
		shown{"Alice Example", "New mail"},
		shown{"New mail", fmt.Sprintf("%d new messages", 2*maxDetailed)},
	)
}

func TestMakesTextFromAMessageFitToShow(t *testing.T) {
	r := notifying(t, ContentSenderSubject)
	r.n.Add(1, []Mail{{
		FromName:    "  Mallory\r\n\u202eelpmaxE  ",
		FromAddress: "mallory@example.org",
		Subject:     "Line one\nLine two\x00\x07 " + strings.Repeat("long ", 100),
	}})

	req := r.requests(1)[0]
	var body map[string]string
	if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
		t.Fatal(err)
	}
	if got, want := body["title"], "Mallory elpmaxE"; got != want {
		t.Errorf("got title %q, want %q", got, want)
	}
	text := []rune(body["message"])
	if !strings.HasPrefix(body["message"], "Line one Line two long long ") || len(text) > maxText || text[len(text)-1] != '…' {
		t.Errorf("got message %q, want one line of at most %d characters that ends in an ellipsis", body["message"], maxText)
	}
}

// ntfy turns away a title of more than 1024 bytes, a message of more than
// 4096, and a JSON document of more than twice that. The longest sender and
// subject there can be, made of the characters that take the most room,
// must stay within all three.
func TestStaysWithinWhatNtfyTakes(t *testing.T) {
	const (
		titleLimit   = 1024
		messageLimit = 4096
		bodyLimit    = 2 * messageLimit
	)
	for _, piece := range []string{"x", "\U0001f600", "<", "\"", "\\", "&", "\u2028x", "é "} {
		r := notifying(t, ContentSenderSubject)
		long := strings.Repeat(piece, 5000)
		r.n.Add(1, []Mail{{FromName: long, FromAddress: "sender@example.org", Subject: long}})

		req := r.requests(1)[0]
		var body map[string]string
		if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
			t.Fatalf("made of %q: %v", piece, err)
		}
		if n := len(req.Body); n > bodyLimit {
			t.Errorf("made of %q: a body of %d bytes, more than %d", piece, n, bodyLimit)
		}
		if n := len(body["title"]); n == 0 || n > titleLimit {
			t.Errorf("made of %q: a title of %d bytes, want some and at most %d", piece, n, titleLimit)
		}
		if n := len(body["message"]); n == 0 || n > messageLimit {
			t.Errorf("made of %q: a message of %d bytes, want some and at most %d", piece, n, messageLimit)
		}
	}
}

func TestSendsTheToken(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t), ContentNone)
	r.opts.Token = func() (string, error) { return token, nil }
	r.start()

	r.n.Add(1, nil)
	if got, want := r.requests(1)[0].Header.Get("Authorization"), "Bearer "+token; got != want {
		t.Errorf("got Authorization %q, want %q", got, want)
	}
}

func TestReadsAddressAndTokenBeforeEveryNotification(t *testing.T) {
	var round atomic.Int64
	r := prepare(t, pushtest.NewEndpoint(t), ContentNone)
	r.opts.Address = func() (string, error) {
		return r.e.Address(fmt.Sprintf("/topic-%d", round.Load())), nil
	}
	r.opts.Token = func() (string, error) { return fmt.Sprintf("token-%d", round.Load()), nil }
	r.start()

	for i := range 2 {
		round.Store(int64(i))
		r.n.Add(1, nil)
		req := r.requests(i + 1)[i]
		if want := fmt.Sprintf(`"topic":"topic-%d"`, i); !strings.Contains(req.Body, want) {
			t.Errorf("notification %d: got body %s, want it to hold %s", i, req.Body, want)
		}
		if got, want := req.Header.Get("Authorization"), fmt.Sprintf("Bearer token-%d", i); got != want {
			t.Errorf("notification %d: got Authorization %q, want %q", i, got, want)
		}
	}
}

func TestCarriesOnWhenAddressOrTokenCannotBeUsed(t *testing.T) {
	var address, tokenValue atomic.Value
	r := prepare(t, pushtest.NewEndpoint(t), ContentNone)
	good := r.e.Address("/" + topic)
	address.Store(good)
	tokenValue.Store(token)
	failing := errors.New("the file is missing")
	r.opts.Address = func() (string, error) {
		if a := address.Load().(string); a != "" {
			return a, nil
		}
		return "", failing
	}
	r.opts.Token = func() (string, error) {
		if tk := tokenValue.Load().(string); tk != "" {
			return tk, nil
		}
		return "", failing
	}
	r.start()

	steps := []struct {
		address, token string
		logged         string
	}{
		{"", token, "reading the notification address: the file is missing"},
		{"http://ntfy.example.org/" + topic, token, "the notification address cannot be used: it must start with https://"},
		{r.e.Address("/"), token, "the notification address cannot be used: it must end with the name of a topic"},
		{"https://elsewhere.example.org/" + topic, token, "the notification address cannot be used: its host elsewhere.example.org is not on the list of allowed hosts"},
		{good, "", "reading the notification token: the file is missing"},
		{good, "two words", "the notification token cannot be used"},
	}
	for _, step := range steps {
		address.Store(step.address)
		tokenValue.Store(step.token)
		r.n.Add(1, nil)
		r.logged(step.logged)
	}
	if n := len(r.e.Requests()); n != 0 {
		t.Fatalf("%d requests were sent, want none", n)
	}

	address.Store(good)
	tokenValue.Store(token)
	r.n.Add(1, nil)
	r.shows(shown{"New mail", "1 new message"})

	if logs := r.logs.String(); strings.Contains(logs, topic) || strings.Contains(logs, "two words") {
		t.Errorf("the log gives away the topic or a token:\n%s", logs)
	}
}

func TestDropsWhatItCannotDeliverAndCarriesOn(t *testing.T) {
	e := pushtest.NewEndpoint(t)
	e.Status(http.StatusInternalServerError)
	r := prepare(t, e, ContentSender)
	r.start()

	r.n.Add(2, []Mail{alice, {FromName: "Bob"}})
	r.logged("notification not delivered, trying again")
	r.requests(8) // four attempts at each of the two
	r.loggedTimes("notification dropped", 2)

	e.Status(http.StatusOK)
	r.n.Add(1, []Mail{{FromName: "Carol"}})
	last := r.requests(9)[8]
	if !strings.Contains(last.Body, `"title":"Carol"`) {
		t.Errorf("got body %s, want the notification about the later message", last.Body)
	}
	if n := strings.Count(r.logs.String(), "notification dropped"); n != 2 {
		t.Errorf("%d notifications logged as dropped, want 2", n)
	}
}

func TestSaysWhatToCheckWhenAPushServerSaysNo(t *testing.T) {
	tests := []struct {
		status int
		hint   string
	}{
		{http.StatusUnauthorized, "check the token"},
		{http.StatusForbidden, "check the token"},
		{http.StatusNotFound, "check that it is the address of a topic"},
	}
	for _, tt := range tests {
		e := pushtest.NewEndpoint(t)
		e.Status(tt.status)
		r := prepare(t, e, ContentNone)
		r.start()

		r.n.Add(1, nil)
		r.logged("notification dropped")
		r.stop()
		if logs := r.logs.String(); !strings.Contains(logs, tt.hint) {
			t.Errorf("status %d: the log does not say to %s:\n%s", tt.status, tt.hint, logs)
		}
		if n := len(e.Requests()); n != 1 {
			t.Errorf("status %d: %d attempts, want 1 since another would end the same way", tt.status, n)
		}
	}
}

func TestSendsWhatIsWaitingBeforeStopping(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t), ContentSender)
	r.opts.MergeWindow = time.Hour
	r.start()

	r.n.Add(2, []Mail{alice, {FromName: "Bob"}})
	time.Sleep(20 * time.Millisecond) // the notifier is now waiting for more mail
	r.stop()
	r.shows(shown{"Alice Example", "New mail"}, shown{"Bob", "New mail"})
}

func TestFinishesWhatIsOnItsWayBeforeStopping(t *testing.T) {
	// The first notification is on its way when the notifier is told to
	// stop, and the push server only answers afterwards. It is not sent a
	// second time, and the mail that arrived in the meantime still goes
	// out.
	e := pushtest.NewEndpoint(t)
	release := make(chan struct{})
	e.Reply(func(n int, w http.ResponseWriter) {
		if n == 1 {
			<-release
		}
		w.WriteHeader(http.StatusOK)
	})
	r := prepare(t, e, ContentSender)
	r.start()

	r.n.Add(1, []Mail{alice})
	r.requests(1)
	r.n.Add(1, []Mail{{FromName: "Bob"}})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		r.stop()
	}()
	select {
	case <-stopped:
		t.Error("the notifier stopped without waiting for the push server's answer")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped

	r.shows(shown{"Alice Example", "New mail"}, shown{"Bob", "New mail"})
	if logs := r.logs.String(); strings.Count(logs, "notification sent") != 2 || strings.Contains(logs, "dropped") {
		t.Errorf("want two notifications logged as sent and none as dropped:\n%s", logs)
	}
}

func TestGivesUpWhenStoppingTakesTooLong(t *testing.T) {
	// The push server takes the first notification and never answers.
	e := pushtest.NewEndpoint(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	e.Reply(func(int, http.ResponseWriter) { <-release })
	r := prepare(t, e, ContentSender)
	r.create()
	r.n.grace = 100 * time.Millisecond
	r.run()

	r.n.Add(2, []Mail{alice, {FromName: "Bob"}})
	r.requests(1)
	begin := time.Now()
	r.stop()
	if took := time.Since(begin); took < 100*time.Millisecond || took > 5*time.Second {
		t.Errorf("stopping took %s, want it to give the push server a moment and no more", took.Round(time.Millisecond))
	}
	r.loggedTimes("notification dropped", 2)
	if n := len(e.Requests()); n != 1 {
		t.Errorf("%d requests, want the one that was on its way and none after giving up", n)
	}
}

func TestStopsAtOnceWhenNothingIsWaiting(t *testing.T) {
	r := notifying(t, ContentSender)
	begin := time.Now()
	r.stop()
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("stopping took %s", took.Round(time.Millisecond))
	}
	if n := len(r.e.Requests()); n != 0 {
		t.Errorf("%d notifications sent without being asked for", n)
	}
}

func TestLogsNeverContainMailOrSecrets(t *testing.T) {
	e := pushtest.NewEndpoint(t)
	r := prepare(t, e, ContentSenderSubject)
	r.opts.Token = func() (string, error) { return token, nil }
	r.start()

	// A notification that goes through, some that are turned away with an
	// answer quoting what was sent in one form or another, one the server
	// has no room for, one it wants a different token for, and one to a
	// server that is down.
	r.n.Add(1, []Mail{alice})
	r.logged("notification sent")

	echoes := []string{
		topic, token, "Alice Example", "Lunch on Friday?",
		`{"title":"Alice Example","message":"Lunch on Friday?"}`,
		"ALICE EXAMPLE wrote about lunch", "Alice&nbsp;Example", "Lunch on Fri",
	}
	for i, echo := range echoes {
		e.Reply(func(_ int, w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, "cannot make sense of "+echo)
		})
		r.n.Add(1, []Mail{alice})
		r.loggedTimes("notification dropped", i+1)
	}

	// The same for a notification that shows nothing of a message, where
	// the answer is logged unless it gives away the topic or the token.
	for i, echo := range []string{topic, token} {
		e.Reply(func(_ int, w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, "cannot make sense of "+echo)
		})
		r.n.Add(1, nil)
		r.loggedTimes("notification dropped", len(echoes)+i+1)
	}

	e.Status(http.StatusServiceUnavailable)
	r.n.Add(1, []Mail{alice})
	r.logged("status 503")

	e.Status(http.StatusForbidden)
	r.n.Add(1, []Mail{alice})
	r.logged("status 403")

	e.Close()
	r.n.Add(1, []Mail{alice})
	r.logged("no answer from the push server")
	r.stop()

	logs := r.logs.String()
	for _, private := range []string{topic, "S3cret", token, "Alice", "alice", "ALICE", "example.org", "Lunch", "lunch", "Friday"} {
		if strings.Contains(logs, private) {
			t.Errorf("the log contains %q", private)
		}
	}
}

// What a push server says about a notification it turns down helps to find
// a mistake, but it is text from outside and may repeat what it was sent. It
// is logged at debug level only, and not at all for a notification that
// showed something of a message.
func TestLogsTheServersExplanationOnlyWhereItIsSafe(t *testing.T) {
	const explanation = "topic is reserved"
	tests := []struct {
		level   slog.Level
		content Content
		mails   []Mail
		want    bool
	}{
		{slog.LevelDebug, ContentNone, nil, true},
		{slog.LevelInfo, ContentNone, nil, false},
		{slog.LevelDebug, ContentNone, []Mail{alice}, true},
		{slog.LevelDebug, ContentSender, nil, true},
		{slog.LevelDebug, ContentSender, []Mail{{Subject: "Only a subject"}}, true},
		{slog.LevelDebug, ContentSender, []Mail{alice}, false},
		{slog.LevelDebug, ContentSenderSubject, []Mail{alice}, false},
		{slog.LevelDebug, ContentSenderSubject, []Mail{{Subject: "Only a subject"}}, false},
	}
	for _, tt := range tests {
		for _, status := range []int{http.StatusBadRequest, http.StatusServiceUnavailable} {
			e := pushtest.NewEndpoint(t)
			e.Reply(func(_ int, w http.ResponseWriter) {
				w.WriteHeader(status)
				io.WriteString(w, explanation)
			})
			r := prepare(t, e, tt.content)
			r.opts.Logger = slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: tt.level}))
			r.start()

			r.n.Add(1, tt.mails)
			r.logged("notification dropped")
			r.stop()
			if got := strings.Contains(r.logs.String(), explanation); got != tt.want {
				t.Errorf("at level %s, showing %s of %d described messages, after status %d: the server's explanation is logged: %v, want %v",
					tt.level, tt.content, len(tt.mails), status, got, tt.want)
			}
		}
	}
}

func TestCheck(t *testing.T) {
	e := pushtest.NewEndpoint(t)
	good := e.Address("/" + topic)
	failing := errors.New("the file is missing")
	tests := []struct {
		name    string
		address string
		token   string // "-" for a notifier without one
		want    string // part of the error, or empty for none
	}{
		{"as it should be", good, "-", ""},
		{"with a token", good, token, ""},
		{"with a slash at the end", good + "/", "-", ""},
		{"an address that cannot be read", "", "-", "reading the notification address: the file is missing"},
		{"plain http", "http://" + e.Host() + "/" + topic, "-", "it must start with https://"},
		{"no topic", e.Address("/"), "-", "it must end with the name of a topic"},
		{"another host", "https://elsewhere.example.org/" + topic, "-", "is not on the list of allowed hosts"},
		{"a token that cannot be read", good, "", "reading the notification token: the file is missing"},
		{"a token with a space", good, "two words", "the notification token cannot be used"},
	}
	for _, tt := range tests {
		r := prepare(t, e, ContentNone)
		r.opts.Address = func() (string, error) {
			if tt.address == "" {
				return "", failing
			}
			return tt.address, nil
		}
		if tt.token != "-" {
			r.opts.Token = func() (string, error) {
				if tt.token == "" {
					return "", failing
				}
				return tt.token, nil
			}
		}
		n, err := New(r.opts)
		if err != nil {
			t.Fatal(err)
		}

		err = n.Check()
		switch {
		case tt.want == "" && err != nil:
			t.Errorf("%s: %v", tt.name, err)
		case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
			t.Errorf("%s: got error %v, want one saying %q", tt.name, err, tt.want)
		}
		if err != nil && (strings.Contains(err.Error(), topic) || strings.Contains(err.Error(), "two words")) {
			t.Errorf("%s: the error gives away the topic or the token: %v", tt.name, err)
		}
		var host *push.HostError
		if got, want := errors.As(err, &host), tt.name == "another host"; got != want {
			t.Errorf("%s: the error names a host that is not allowed: %v, want %v", tt.name, got, want)
		}
	}
	if n := len(e.Requests()); n != 0 {
		t.Errorf("checking sent %d requests, want none", n)
	}
}

func TestNewChecksItsOptions(t *testing.T) {
	sender, err := push.NewSender(push.Options{})
	if err != nil {
		t.Fatal(err)
	}
	address := func() (string, error) { return "", nil }

	if _, err := New(Options{Address: address, Sender: sender}); err != nil {
		t.Errorf("valid options rejected: %v", err)
	}
	if _, err := New(Options{Sender: sender}); err == nil {
		t.Error("accepted without an address source")
	}
	if _, err := New(Options{Address: address}); err == nil {
		t.Error("accepted without a sender")
	}
	for _, content := range []Content{-1, ContentSenderSubject + 1} {
		if _, err := New(Options{Address: address, Sender: sender, Content: content}); err == nil {
			t.Errorf("accepted content level %d", content)
		}
	}
}

func TestParseContent(t *testing.T) {
	for _, level := range []Content{ContentNone, ContentSender, ContentSenderSubject} {
		got, err := ParseContent(level.String())
		if err != nil || got != level {
			t.Errorf("ParseContent(%q) = %v, %v, want %v", level.String(), got, err, level)
		}
	}
	for _, s := range []string{"", "None", "subject", "sender + subject", "sender,subject", "all", "full"} {
		if got, err := ParseContent(s); err == nil || got != ContentNone {
			t.Errorf("ParseContent(%q) = %v, %v, want an error and the level that shows nothing", s, got, err)
		}
	}
}

// What is known of a message is mail content, and must not leak through a
// Mail that gets printed or logged.
func TestMailKeepsItsContentToItself(t *testing.T) {
	mails := []Mail{alice}

	var logs bytes.Buffer
	for _, handler := range []slog.Handler{
		slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
		slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
	} {
		slog.New(handler).Info("mail", "mail", alice, "pointer", &alice, "mails", mails, "inside", struct{ M Mail }{alice})
	}
	outputs := map[string]string{"the log": logs.String()}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		outputs[verb] = fmt.Sprintf(verb+" "+verb+" "+verb, alice, &alice, mails)
	}
	asJSON, err := json.Marshal([]any{alice, &alice, mails})
	if err != nil {
		t.Fatal(err)
	}
	outputs["JSON"] = string(asJSON)

	for where, output := range outputs {
		for _, private := range []string{"Alice", "alice", "example.org", "Lunch", "Friday"} {
			if strings.Contains(output, private) {
				t.Errorf("%s shows %q: %s", where, private, output)
			}
		}
	}
}
