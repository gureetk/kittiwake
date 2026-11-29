package imapwatch

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// patience is how long a test waits for something that should happen at
// once. It is generous so that a slow machine does not fail the tests.
const patience = 10 * time.Second

// server is what both kinds of test server have in common.
type server interface {
	Addr() string
	TLSConfig() *tls.Config
}

// run is a watcher under test.
type run struct {
	t       *testing.T
	opts    Options
	events  chan Event   // NewMail events
	resyncs atomic.Int64 // how many Resync events there have been
	logs    *lockedBuffer
	stop    func()
}

// prepare sets up a watcher for the inbox on srv without starting it, so
// that a test can change the options first.
func prepare(t *testing.T, srv server) *run {
	t.Helper()
	r := &run{t: t, events: make(chan Event, 64), logs: &lockedBuffer{}}
	r.opts = Options{
		Account:  "test",
		Addr:     srv.Addr(),
		Username: imaptest.Username,
		Password: func() (string, error) { return imaptest.Password, nil },
		Folder:   "INBOX",
		OnEvent: func(e Event) {
			if e.Kind == Resync {
				r.resyncs.Add(1)
				return
			}
			r.events <- e
		},
		Logger:    slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		TLSConfig: srv.TLSConfig(),
	}
	return r
}

// start runs the watcher until the test ends. Timings are short, and unless
// tune says otherwise there is no IDLE refresh and a persistent failure is
// not retried within the life of a test.
func (r *run) start(tune func(*Watcher)) {
	r.t.Helper()
	w, err := New(r.opts)
	if err != nil {
		r.t.Fatal(err)
	}
	w.idleRefresh = time.Hour
	w.commandTimeout = patience
	w.dialTimeout = patience
	w.shutdownGrace = time.Second
	w.retry = retryPolicy{
		min:         5 * time.Millisecond,
		max:         20 * time.Millisecond,
		slowMin:     time.Hour,
		slowMax:     time.Hour,
		stableAfter: time.Hour,
		jitter:      func(d time.Duration) time.Duration { return d },
	}
	if tune != nil {
		tune(w)
	}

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
				r.t.Error("the watcher did not stop")
			}
		})
	}
	r.t.Cleanup(func() {
		r.stop()
		if r.t.Failed() {
			r.t.Logf("watcher log:\n%s", r.logs)
		}
	})
}

// watch prepares and starts a watcher in one step.
func watch(t *testing.T, srv server, tune func(*Watcher)) *run {
	t.Helper()
	r := prepare(t, srv)
	r.start(tune)
	return r
}

// collect waits until n new messages have been reported and returns their
// UIDs in the order they were reported.
func (r *run) collect(n int) []uint32 {
	r.t.Helper()
	var uids []uint32
	deadline := time.After(patience)
	for len(uids) < n {
		select {
		case e := <-r.events:
			uids = append(uids, e.UIDs...)
		case <-deadline:
			r.t.Fatalf("%d of %d new messages reported", len(uids), n)
		}
	}
	return uids
}

// quiet fails the test if any mail is reported within d.
func (r *run) quiet(d time.Duration) {
	r.t.Helper()
	select {
	case e := <-r.events:
		r.t.Fatalf("unexpected report of UIDs %v", e.UIDs)
	case <-time.After(d):
	}
}

// logged waits for a log line containing text.
func (r *run) logged(text string) {
	r.t.Helper()
	eventually(r.t, fmt.Sprintf("a log line containing %q", text), func() bool {
		return strings.Contains(r.logs.String(), text)
	})
}

// eventually waits for cond to become true.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// idling waits until a watcher has entered IDLE n times in total.
func idling(t *testing.T, srv *imaptest.Server, n int) {
	t.Helper()
	eventually(t, fmt.Sprintf("IDLE number %d", n), func() bool { return srv.Idles() >= n })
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

func TestReportsNewMail(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := watch(t, srv, nil)
	idling(t, srv, 1)

	uid := srv.Deliver("INBOX")
	select {
	case e := <-r.events:
		if e.Account != "test" || e.Folder != "INBOX" || e.UIDValidity == 0 || !reflect.DeepEqual(e.UIDs, []uint32{uid}) {
			t.Errorf("got %+v, want UID %d in INBOX of account test", e, uid)
		}
	case <-time.After(patience):
		t.Fatal("the message was not reported")
	}

	second, third := srv.Deliver("INBOX"), srv.Deliver("INBOX")
	if got, want := r.collect(2), []uint32{second, third}; !reflect.DeepEqual(got, want) {
		t.Errorf("got UIDs %v, want %v", got, want)
	}
	r.quiet(50 * time.Millisecond)
}

func TestLeavesOlderMailAlone(t *testing.T) {
	srv := imaptest.NewServer(t)
	for range 3 {
		srv.Deliver("INBOX")
	}
	r := watch(t, srv, nil)
	idling(t, srv, 1)
	r.quiet(50 * time.Millisecond)

	uid := srv.Deliver("INBOX")
	if got := r.collect(1); got[0] != uid {
		t.Errorf("got UID %d, want %d", got[0], uid)
	}
}

func TestWatchesTheConfiguredFolder(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.CreateFolder("Lists/Kittiwake")
	r := prepare(t, srv)
	r.opts.Folder = "Lists/Kittiwake"
	r.start(nil)
	idling(t, srv, 1)

	srv.Deliver("INBOX")
	r.quiet(50 * time.Millisecond)

	uid := srv.Deliver("Lists/Kittiwake")
	select {
	case e := <-r.events:
		if e.Folder != "Lists/Kittiwake" || !reflect.DeepEqual(e.UIDs, []uint32{uid}) {
			t.Errorf("got %+v, want UID %d in Lists/Kittiwake", e, uid)
		}
	case <-time.After(patience):
		t.Fatal("the message was not reported")
	}
}

func TestKeepsWatchingAfterADisconnect(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := watch(t, srv, nil)
	idling(t, srv, 1)

	srv.DropConnections()
	idling(t, srv, 2)
	r.logged("connection lost")

	uid := srv.Deliver("INBOX")
	if got := r.collect(1); got[0] != uid {
		t.Errorf("got UID %d, want %d", got[0], uid)
	}
}

func TestReportsMailThatArrivedDuringAnOutage(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.Deliver("INBOX")
	r := watch(t, srv, nil)
	idling(t, srv, 1)

	// Hold the server so the watcher cannot get back in before the mail is
	// there.
	release := srv.Hold()
	srv.DropConnections()
	first, second := srv.Deliver("INBOX"), srv.Deliver("INBOX")
	release()

	if got, want := r.collect(2), []uint32{first, second}; !reflect.DeepEqual(got, want) {
		t.Errorf("got UIDs %v, want %v", got, want)
	}
	r.quiet(50 * time.Millisecond)
}

func TestReportsALargeBacklogInBatches(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := watch(t, srv, func(w *Watcher) { w.batch = 2 })
	idling(t, srv, 1)

	release := srv.Hold()
	srv.DropConnections()
	var want []uint32
	for range 5 {
		want = append(want, srv.Deliver("INBOX"))
	}
	release()

	var got []uint32
	for len(got) < len(want) {
		select {
		case e := <-r.events:
			if len(e.UIDs) > 2 {
				t.Errorf("an event carries %d UIDs, more than the batch size", len(e.UIDs))
			}
			got = append(got, e.UIDs...)
		case <-time.After(patience):
			t.Fatalf("got UIDs %v, want %v", got, want)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got UIDs %v, want %v", got, want)
	}
}

func TestRefreshFindsMailTheServerNeverAnnounced(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.SetMuted(true)
	r := watch(t, srv, func(w *Watcher) { w.idleRefresh = 20 * time.Millisecond })
	idling(t, srv, 1)

	uid := srv.Deliver("INBOX")
	if got := r.collect(1); got[0] != uid {
		t.Errorf("got UID %d, want %d", got[0], uid)
	}
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections, want the refresh to reuse the first", n)
	}
}

func TestRefreshKeepsTheConnection(t *testing.T) {
	srv := imaptest.NewServer(t)
	watch(t, srv, func(w *Watcher) { w.idleRefresh = 10 * time.Millisecond })
	idling(t, srv, 5)

	if c, l := srv.Connections(), srv.Logins(); c != 1 || l != 1 {
		t.Errorf("%d connections and %d logins after five rounds of IDLE, want 1 and 1", c, l)
	}
}

func TestNoticesMailRightAfterADeletion(t *testing.T) {
	srv := imaptest.NewServer(t)
	old := srv.Deliver("INBOX")
	srv.Deliver("INBOX")
	r := watch(t, srv, nil)
	idling(t, srv, 1)

	// The folder ends up holding as many messages as before. Only a watcher
	// that follows the deletion sees the delivery as growth.
	srv.Remove("INBOX", old)
	uid := srv.Deliver("INBOX")
	if got := r.collect(1); got[0] != uid {
		t.Errorf("got UID %d, want %d", got[0], uid)
	}
}

func TestStartsOverWhenTheFolderIsRenumbered(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := watch(t, srv, nil)
	idling(t, srv, 1)
	srv.Deliver("INBOX")
	srv.Deliver("INBOX")
	r.collect(2)

	release := srv.Hold()
	srv.ReplaceFolder("INBOX")
	srv.Deliver("INBOX") // cannot be told apart from older mail
	srv.DropConnections()
	release()
	idling(t, srv, 2)
	r.logged("renumbered")
	r.quiet(50 * time.Millisecond)

	// This UID is no higher than ones reported before the folder was
	// replaced, so it is only reported if the watcher really started over.
	uid := srv.Deliver("INBOX")
	if got := r.collect(1); got[0] != uid {
		t.Errorf("got UID %d, want %d", got[0], uid)
	}
}

func TestSaysWhenItCannotAccountForThePast(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.Deliver("INBOX")
	r := watch(t, srv, nil)
	idling(t, srv, 1)

	// Mail may have arrived before the watcher started.
	if n := r.resyncs.Load(); n != 1 {
		t.Fatalf("%d Resync events after the first connection, want 1", n)
	}

	// An outage is different: the watcher knows what it had seen.
	srv.DropConnections()
	idling(t, srv, 2)
	r.logged("reconnected")
	if n := r.resyncs.Load(); n != 1 {
		t.Errorf("%d Resync events after reconnecting to an unchanged folder, want 1", n)
	}

	// A renumbered folder leaves it in the dark again.
	release := srv.Hold()
	srv.ReplaceFolder("INBOX")
	srv.DropConnections()
	release()
	r.logged("renumbered")
	eventually(t, "a second Resync event", func() bool { return r.resyncs.Load() == 2 })
}

func TestWrongPasswordIsNotHammered(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.SetPassword("something else")
	r := watch(t, srv, nil)

	r.logged("cannot watch the folder")
	r.logged("AUTHENTICATIONFAILED")
	time.Sleep(100 * time.Millisecond) // many times the wait after a network error
	if n := srv.Logins(); n != 1 {
		t.Errorf("%d login attempts in a row with a rejected password, want 1", n)
	}
}

func TestPicksUpAChangedPassword(t *testing.T) {
	srv := imaptest.NewServer(t)
	var calls atomic.Int64
	r := prepare(t, srv)
	r.opts.Password = func() (string, error) {
		if calls.Add(1) == 1 {
			return "an old password", nil
		}
		return imaptest.Password, nil
	}
	r.start(func(w *Watcher) { w.retry.slowMin, w.retry.slowMax = 10*time.Millisecond, 10*time.Millisecond })

	idling(t, srv, 1)
	if n := calls.Load(); n != 2 {
		t.Errorf("the password was read %d times, want once per attempt", n)
	}
}

func TestUnreadablePasswordIsNotOfferedToTheServer(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := prepare(t, srv)
	r.opts.Password = func() (string, error) { return "", fmt.Errorf("no such file") }
	r.start(nil)

	r.logged("reading the password")
	if n := srv.Connections(); n != 0 {
		t.Errorf("%d connections made without a password, want none", n)
	}
}

func TestWaitsForAMissingFolder(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := prepare(t, srv)
	r.opts.Folder = "Lists"
	r.start(func(w *Watcher) { w.retry.slowMin, w.retry.slowMax = 10*time.Millisecond, 10*time.Millisecond })
	r.logged("cannot watch the folder")

	srv.CreateFolder("Lists")
	idling(t, srv, 1)
	uid := srv.Deliver("Lists")
	if got := r.collect(1); got[0] != uid {
		t.Errorf("got UID %d, want %d", got[0], uid)
	}
}

func TestMissingFolderIsNotHammered(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := prepare(t, srv)
	r.opts.Folder = "Lists"
	r.start(nil)

	r.logged("cannot watch the folder")
	time.Sleep(100 * time.Millisecond)
	if n := srv.Logins(); n != 1 {
		t.Errorf("%d logins in a row for a folder that does not exist, want 1", n)
	}
}

func TestDropsAServerThatStopsAnswering(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := watch(t, srv, func(w *Watcher) {
		w.idleRefresh = 10 * time.Millisecond
		w.commandTimeout = 100 * time.Millisecond
	})
	idling(t, srv, 1)

	release := srv.Hold()
	r.logged("no answer from the server")
	eventually(t, "a new connection", func() bool { return srv.Connections() >= 2 })
	release()

	uid := srv.Deliver("INBOX")
	if got := r.collect(1); got[0] != uid {
		t.Errorf("got UID %d, want %d", got[0], uid)
	}
}

func TestStopsWithoutDelayAndLogsOut(t *testing.T) {
	srv := imaptest.NewServer(t)
	// A long grace period, so that a quick stop can only mean the session
	// ended by itself and was not cut off.
	r := watch(t, srv, func(w *Watcher) { w.shutdownGrace = time.Minute })
	idling(t, srv, 1)

	begin := time.Now()
	r.stop()
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("stopping took %s", took.Round(time.Millisecond))
	}
	if !slices.Contains(srv.Commands(), "LOGOUT") {
		t.Errorf("no LOGOUT among the commands sent: %v", srv.Commands())
	}
}

func TestStopsEvenIfTheServerIsSilent(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := watch(t, srv, func(w *Watcher) { w.shutdownGrace = 50 * time.Millisecond })
	idling(t, srv, 1)

	srv.Hold()
	begin := time.Now()
	r.stop()
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("stopping took %s with a silent server", took.Round(time.Millisecond))
	}
}

func TestStopsWhileWaitingToReconnect(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.SetPassword("something else")
	r := watch(t, srv, nil)
	r.logged("cannot watch the folder") // now waiting an hour to try again

	begin := time.Now()
	r.stop()
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("stopping took %s", took.Round(time.Millisecond))
	}
}

// The watcher must never change a mailbox. It opens the folder with EXAMINE,
// the read-only form of SELECT, and sends nothing but the commands below.
func TestSendsOnlyReadOnlyCommands(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.Deliver("INBOX")
	r := watch(t, srv, func(w *Watcher) { w.idleRefresh = 10 * time.Millisecond })
	idling(t, srv, 3)
	srv.Deliver("INBOX")
	r.collect(1)
	srv.DropConnections()
	idling(t, srv, 5)
	r.stop()

	allowed := []string{"CAPABILITY", "AUTHENTICATE", "LOGIN", "EXAMINE", "UID SEARCH", "IDLE", "LOGOUT"}
	commands := srv.Commands()
	for _, name := range commands {
		if !slices.Contains(allowed, name) {
			t.Errorf("the watcher sent %s", name)
		}
	}
	if !slices.Contains(commands, "EXAMINE") {
		t.Errorf("no EXAMINE among the commands sent: %v", commands)
	}
}

func TestLogsCarryNoCredentialsOrMailContent(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := prepare(t, srv)
	r.opts.Details = 5 // so that the watcher has mail content to give away
	r.start(func(w *Watcher) { w.retry.slowMin, w.retry.slowMax = 10*time.Millisecond, 10*time.Millisecond })
	idling(t, srv, 1)
	srv.Deliver("INBOX")
	if e := r.next(); len(e.Messages) != 1 || e.Messages[0].Subject != "Test message" {
		t.Fatalf("the message was not described:%s", show(e.Messages))
	}
	srv.RefuseDetails(true)
	srv.Deliver("INBOX")
	r.collect(1)
	r.logged("would not say who new mail is from")

	// A lost connection and a rejected login, to get every kind of message.
	srv.SetPassword("something else")
	srv.DropConnections()
	r.logged("cannot watch the folder")
	r.logged("server response")
	srv.SetPassword(imaptest.Password)
	idling(t, srv, 2)
	r.stop()

	logs := r.logs.String()
	for _, private := range []string{imaptest.Password, imaptest.Username, "sender@example.org", "Sender", "Test message"} {
		if strings.Contains(logs, private) {
			t.Errorf("the log contains %q", private)
		}
	}
}

func TestRefusesAnUntrustedCertificate(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := prepare(t, srv)
	r.opts.TLSConfig = nil // trust only what the system trusts
	r.start(nil)

	r.logged("connection failed")
	r.logged("certificate")
	if n := srv.Logins(); n != 0 {
		t.Errorf("%d login attempts on a server that failed verification, want none", n)
	}
	if strings.Contains(srv.Transcript(), "AUTHENTICATE") || strings.Contains(srv.Transcript(), "LOGIN ") {
		t.Error("credentials were sent to a server that failed verification")
	}
}

// plainServer is a listener that does not speak TLS.
type plainServer struct{ ln net.Listener }

func (p plainServer) Addr() string           { return p.ln.Addr().String() }
func (p plainServer) TLSConfig() *tls.Config { return nil }

func TestExplainsAPortWithoutTLS(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var connections atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			// What a server expecting STARTTLS says first, in the clear.
			conn.Write([]byte("* OK IMAP4rev1 server ready\r\n"))
			io.Copy(io.Discard, conn)
			conn.Close()
		}
	}()
	r := watch(t, plainServer{ln}, nil)

	r.logged("did not answer with TLS")
	time.Sleep(100 * time.Millisecond)
	if n := connections.Load(); n != 1 {
		t.Errorf("%d connections to a port without TLS, want 1", n)
	}
}

func TestNewChecksItsOptions(t *testing.T) {
	good := Options{
		Addr:     "imap.example.org:993",
		Username: "user@example.org",
		Password: func() (string, error) { return "", nil },
		Folder:   "INBOX",
		OnEvent:  func(Event) {},
	}
	if _, err := New(good); err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}

	tests := map[string]func(*Options){
		"address without port": func(o *Options) { o.Addr = "imap.example.org" },
		"address without host": func(o *Options) { o.Addr = ":993" },
		"no username":          func(o *Options) { o.Username = "" },
		"no password source":   func(o *Options) { o.Password = nil },
		"no folder":            func(o *Options) { o.Folder = "" },
		"no event handler":     func(o *Options) { o.OnEvent = nil },
		"negative details":     func(o *Options) { o.Details = -1 },
	}
	for name, breakIt := range tests {
		opts := good
		breakIt(&opts)
		if _, err := New(opts); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
