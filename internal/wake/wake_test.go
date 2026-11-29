package wake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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

// secret is the part of the wake address that must stay out of the logs.
const secret = "/upS3cretTopicName?up=1"

// run is a waker under test.
type run struct {
	t    *testing.T
	e    *pushtest.Endpoint
	opts Options
	w    *Waker
	logs *lockedBuffer
	stop func()
}

// prepare sets up a waker that posts to e, without starting it. Signals are
// merged over a few milliseconds and otherwise go out at once, and a failed
// one is tried three more times without delay.
func prepare(t *testing.T, e *pushtest.Endpoint) *run {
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
		Address:     func() (string, error) { return e.Address(secret), nil },
		Sender:      sender,
		Logger:      slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		MergeWindow: 5 * time.Millisecond,
		MinGap:      time.Millisecond,
	}
	return r
}

// start runs the waker until the test ends or stop is called.
func (r *run) start() {
	r.t.Helper()
	w, err := New(r.opts)
	if err != nil {
		r.t.Fatal(err)
	}
	r.w = w

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	var once sync.Once
	r.stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(patience):
				r.t.Error("the waker did not stop")
			}
		})
	}
	r.t.Cleanup(func() {
		r.stop()
		if r.t.Failed() {
			r.t.Logf("waker log:\n%s", r.logs)
		}
	})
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

// logged waits for a log line containing text.
func (r *run) logged(text string) {
	r.t.Helper()
	deadline := time.Now().Add(patience)
	for !strings.Contains(r.logs.String(), text) {
		if time.Now().After(deadline) {
			r.t.Fatalf("gave up waiting for a log line containing %q", text)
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

func TestSendsASignal(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t))
	r.start()
	r.w.Trigger()

	got := r.requests(1)[0]
	if got.Method != "POST" || got.Path+"?"+got.Query != secret {
		t.Errorf("got %s %s?%s, want a POST to the wake address", got.Method, got.Path, got.Query)
	}
	// UnifiedPush wants a message of 1 to 4096 bytes. This one says nothing.
	if got.Body != "wake" {
		t.Errorf("body = %q, want %q", got.Body, "wake")
	}
	if ttl := got.Header.Get("TTL"); ttl != "86400" {
		t.Errorf("TTL = %q, want a day in seconds", ttl)
	}
	r.logged("wake signal sent")
}

func TestMergesABurstIntoOneSignal(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t))
	r.opts.MergeWindow = 50 * time.Millisecond
	r.opts.MinGap = time.Hour // a second signal would not come before the test is over
	r.start()

	for range 20 {
		r.w.Trigger()
		time.Sleep(time.Millisecond)
	}
	r.requests(1)
	time.Sleep(100 * time.Millisecond)
	if n := len(r.e.Requests()); n != 1 {
		t.Errorf("%d signals for one burst, want 1", n)
	}
}

func TestKeepsSignalsApart(t *testing.T) {
	const gap = 200 * time.Millisecond
	r := prepare(t, pushtest.NewEndpoint(t))
	r.opts.MinGap = gap
	r.start()

	r.w.Trigger()
	r.requests(1)
	r.logged("wake signal sent")
	r.w.Trigger()
	got := r.requests(2)

	// The gap runs from the end of one signal to the start of the next,
	// and the endpoint stamps each a little after it was sent.
	if apart := got[1].At.Sub(got[0].At); apart < gap-20*time.Millisecond {
		t.Errorf("signals %s apart, want at least %s", apart.Round(time.Millisecond), gap)
	}
}

func TestSignalsAgainForMailThatArrivesWhileSending(t *testing.T) {
	e := pushtest.NewEndpoint(t)
	arrived, release := make(chan struct{}), make(chan struct{})
	e.Reply(func(n int, w http.ResponseWriter) {
		if n == 1 {
			close(arrived)
			<-release
		}
		w.WriteHeader(http.StatusCreated)
	})
	r := prepare(t, e)
	r.start()

	r.w.Trigger()
	<-arrived
	// The app may act on the first signal before this mail is there.
	r.w.Trigger()
	close(release)
	r.requests(2)
}

func TestReadsTheAddressBeforeEverySignal(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t))
	var calls atomic.Int64
	r.opts.Address = func() (string, error) {
		return r.e.Address(fmt.Sprintf("/up%d", calls.Add(1))), nil
	}
	r.start()

	r.w.Trigger()
	r.requests(1)
	r.logged("wake signal sent")
	r.w.Trigger()
	got := r.requests(2)
	if got[0].Path != "/up1" || got[1].Path != "/up2" {
		t.Errorf("posted to %s and %s, want /up1 and then /up2", got[0].Path, got[1].Path)
	}
}

func TestCarriesOnWhenTheAddressCannotBeRead(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t))
	var calls atomic.Int64
	r.opts.Address = func() (string, error) {
		if calls.Add(1) == 1 {
			return "", errors.New("open wake-url: no such file or directory")
		}
		return r.e.Address(secret), nil
	}
	r.start()

	r.w.Trigger()
	r.logged("reading the wake address")
	if n := len(r.e.Requests()); n != 0 {
		t.Fatalf("%d requests without an address", n)
	}
	r.w.Trigger()
	r.requests(1)
}

func TestRefusesAnAddressThatIsNotAllowed(t *testing.T) {
	e, other := pushtest.NewEndpoint(t), pushtest.NewEndpoint(t)
	r := prepare(t, e)
	r.opts.Address = func() (string, error) { return other.Address(secret), nil }
	r.start()

	r.w.Trigger()
	r.logged("not on the list of allowed hosts")
	if n := len(other.Requests()); n != 0 {
		t.Errorf("%d requests reached a host that is not allowed", n)
	}
}

func TestSaysWhenTheAddressIsNoLongerInUse(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		e := pushtest.NewEndpoint(t)
		e.Status(code)
		r := prepare(t, e)
		r.start()

		r.w.Trigger()
		r.logged("the address is no longer in use")
		if n := len(e.Requests()); n != 1 {
			t.Errorf("status %d: %d requests, want 1", code, n)
		}
	}
}

func TestDropsASignalItCannotDeliverAndCarriesOn(t *testing.T) {
	e := pushtest.NewEndpoint(t)
	e.Status(http.StatusServiceUnavailable)
	r := prepare(t, e)
	r.start()

	r.w.Trigger()
	r.logged("wake signal not delivered, trying again")
	r.logged("wake signal dropped")
	if n := len(e.Requests()); n != 4 {
		t.Errorf("%d attempts, want 4", n)
	}

	e.Status(http.StatusCreated)
	r.w.Trigger()
	r.requests(5)
	r.logged("wake signal sent")
}

func TestLeavesAPushServerAloneWhenAsked(t *testing.T) {
	e := pushtest.NewEndpoint(t)
	e.Reply(func(n int, w http.ResponseWriter) {
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	sender, err := push.NewSender(push.Options{
		AllowedHosts: []string{e.Host()},
		Waits:        []time.Duration{}, // one attempt per signal
		TLSConfig:    e.TLSConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	r := prepare(t, e)
	r.opts.Sender = sender
	r.start()

	r.w.Trigger()
	r.logged("wake signal dropped")
	r.w.Trigger()
	got := r.requests(2)
	if apart := got[1].At.Sub(got[0].At); apart < time.Second-50*time.Millisecond {
		t.Errorf("the next signal came %s after the server asked for a second of quiet", apart.Round(time.Millisecond))
	}
}

func TestSendsAnOwedSignalBeforeStopping(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t))
	r.opts.MergeWindow = time.Hour // left alone, the signal would never go
	r.start()

	r.w.Trigger()
	time.Sleep(20 * time.Millisecond) // let the waker pick the request up
	r.stop()
	if n := len(r.e.Requests()); n != 1 {
		t.Errorf("%d signals sent while stopping, want the one that was owed", n)
	}
}

func TestSendsASignalAskedForAtTheLastMoment(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t))
	r.opts.MergeWindow = time.Hour
	w, err := New(r.opts)
	if err != nil {
		t.Fatal(err)
	}
	// Asked for and cancelled before the waker ever ran.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.Trigger()
	w.Run(ctx)
	if n := len(r.e.Requests()); n != 1 {
		t.Errorf("%d signals, want the one that was owed", n)
	}
}

func TestStopsAtOnceWhenNothingIsOwed(t *testing.T) {
	r := prepare(t, pushtest.NewEndpoint(t))
	r.start()

	begin := time.Now()
	r.stop()
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("stopping took %s", took.Round(time.Millisecond))
	}
	if n := len(r.e.Requests()); n != 0 {
		t.Errorf("%d signals sent without being asked for", n)
	}
}

func TestLogsNeverContainTheAddress(t *testing.T) {
	e := pushtest.NewEndpoint(t)
	r := prepare(t, e)
	r.start()

	// A signal that goes through, one that is turned away with an answer
	// quoting the address, one to an address that is gone, and one to a
	// server that is down.
	r.w.Trigger()
	r.logged("wake signal sent")

	e.Reply(func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "cannot publish to "+secret)
	})
	r.w.Trigger()
	r.logged("status 400")

	e.Status(http.StatusServiceUnavailable)
	r.w.Trigger()
	r.logged("status 503")

	e.Status(http.StatusNotFound)
	r.w.Trigger()
	r.logged("status 404")

	e.Close()
	r.w.Trigger()
	r.logged("no answer from the push server")
	r.stop()

	logs := r.logs.String()
	for _, part := range []string{"S3cret", "upS3cretTopicName", "up=1"} {
		if strings.Contains(logs, part) {
			t.Errorf("the log contains %q, part of the wake address", part)
		}
	}
}

func TestLogsTheServersExplanationAtDebugLevelOnly(t *testing.T) {
	const explanation = "topic is reserved"
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		e := pushtest.NewEndpoint(t)
		e.Reply(func(_ int, w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, explanation)
		})
		r := prepare(t, e)
		r.opts.Logger = slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: level}))
		r.start()

		r.w.Trigger()
		r.logged("wake signal dropped")
		r.stop()
		if got, want := strings.Contains(r.logs.String(), explanation), level == slog.LevelDebug; got != want {
			t.Errorf("at level %s the server's explanation is logged: %v, want %v", level, got, want)
		}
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
}
