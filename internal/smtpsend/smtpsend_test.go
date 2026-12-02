package smtpsend

import (
	"context"
	"errors"
	"net"
	"net/smtp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/smtptest"
)

const (
	user     = "user@example.org"
	password = "correct horse"
)

var message = []byte("From: user@example.org\r\nTo: friend@example.net\r\nSubject: hello\r\n\r\nHello.\r\n")

func newServer(t *testing.T, opts smtptest.Options) *smtptest.Server {
	t.Helper()
	opts.Username, opts.Password = user, password
	return smtptest.New(t, opts)
}

type senderOpts struct {
	mode     TLSMode
	password func() (string, error)
	timeout  time.Duration
	noTrust  bool
}

func newSender(t *testing.T, srv *smtptest.Server, o senderOpts) *Sender {
	t.Helper()
	if o.mode == TLSByPort {
		o.mode = TLSStartTLS
	}
	if o.password == nil {
		o.password = func() (string, error) { return password, nil }
	}
	opts := Options{
		Account: "test", Addr: srv.Addr, TLS: o.mode, Username: user, Password: o.password,
		TLSConfig: srv.TLSConfig(), CommandTimeout: o.timeout,
	}
	if o.noTrust {
		opts.TLSConfig = nil
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func asError(t *testing.T, err error) *Error {
	t.Helper()
	var se *Error
	if !errors.As(err, &se) {
		t.Fatalf("error %v (%T) is not an *Error", err, err)
	}
	return se
}

func TestSendWithSTARTTLS(t *testing.T) {
	srv := newServer(t, smtptest.Options{Size: 1 << 20})
	s := newSender(t, srv, senderOpts{})
	sent, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net", "other@example.net"}}, message)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Reply != "250 2.0.0 Ok: queued as Q1" {
		t.Errorf("reply %q", sent.Reply)
	}
	msgs := srv.Messages()
	if len(msgs) != 1 {
		t.Fatalf("%d messages", len(msgs))
	}
	m := msgs[0]
	if m.From != user || !slices.Equal(m.To, []string{"friend@example.net", "other@example.net"}) {
		t.Errorf("envelope %q %q", m.From, m.To)
	}
	size := "SIZE=" + strconv.Itoa(len(message))
	if !slices.Equal(m.Params, []string{size}) {
		t.Errorf("parameters %q", m.Params)
	}
	if got := strings.ReplaceAll(string(message), "\r\n", "\n"); string(m.Data) != got {
		t.Errorf("data %q", m.Data)
	}
	want := []string{"CONNECT", "EHLO localhost", "STARTTLS", "TLS", "EHLO localhost", "AUTH PLAIN",
		"MAIL FROM:<user@example.org> " + size, "RCPT TO:<friend@example.net>", "RCPT TO:<other@example.net>", "DATA", "QUIT"}
	if got := srv.Commands(); !slices.Equal(got, want) {
		t.Errorf("commands\n got %q\nwant %q", got, want)
	}
}

func TestSendWithImplicitTLS(t *testing.T) {
	srv := newServer(t, smtptest.Options{Implicit: true})
	s := newSender(t, srv, senderOpts{mode: TLSImplicit})
	if _, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message); err != nil {
		t.Fatal(err)
	}
	cmds := srv.Commands()
	if cmds[0] != "CONNECT" || cmds[1] != "TLS" || slices.Contains(cmds, "STARTTLS") {
		t.Errorf("commands %q", cmds)
	}
	if len(srv.Messages()) != 1 {
		t.Error("not sent")
	}
}

func TestPortDecidesTLS(t *testing.T) {
	for addr, implicit := range map[string]bool{"smtp.example.org:465": true, "smtp.example.org:587": false, "smtp.example.org:25": false} {
		s, err := New(Options{Addr: addr, Password: func() (string, error) { return "", nil }})
		if err != nil {
			t.Fatal(err)
		}
		if s.implicit != implicit {
			t.Errorf("%s: implicit %v", addr, s.implicit)
		}
	}
	for _, addr := range []string{"smtp.example.org", ":465", "smtp.example.org:"} {
		if _, err := New(Options{Addr: addr, Password: func() (string, error) { return "", nil }}); err == nil {
			t.Errorf("%q accepted", addr)
		}
	}
}

func TestLoginMechanism(t *testing.T) {
	srv := newServer(t, smtptest.Options{Mechanisms: []string{"LOGIN"}})
	s := newSender(t, srv, senderOpts{})
	if _, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(srv.Commands(), "AUTH LOGIN") {
		t.Errorf("commands %q", srv.Commands())
	}

	srv = newServer(t, smtptest.Options{Mechanisms: []string{"CRAM-MD5"}})
	s = newSender(t, srv, senderOpts{})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	if se := asError(t, err); se.Kind != Unsupported || se.Step != StepLogin {
		t.Errorf("error %v, kind %v", err, se.Kind)
	}
}

func TestNoSTARTTLSMeansNothingSent(t *testing.T) {
	srv := newServer(t, smtptest.Options{NoSTARTTLS: true})
	s := newSender(t, srv, senderOpts{})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	if se := asError(t, err); se.Kind != Unsupported || se.Step != StepConnect {
		t.Errorf("error %v, kind %v", err, se.Kind)
	}
	for _, c := range srv.Commands() {
		if strings.HasPrefix(c, "AUTH") || strings.HasPrefix(c, "MAIL") {
			t.Errorf("sent %q without TLS", c)
		}
	}
}

func TestUntrustedCertificate(t *testing.T) {
	for _, mode := range []TLSMode{TLSStartTLS, TLSImplicit} {
		srv := newServer(t, smtptest.Options{Implicit: mode == TLSImplicit})
		s := newSender(t, srv, senderOpts{mode: mode, noTrust: true})
		_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
		se := asError(t, err)
		if se.Kind != Unsupported || !strings.Contains(err.Error(), "certificate") {
			t.Errorf("mode %d: error %v, kind %v", mode, err, se.Kind)
		}
		if srv.Logins() != 0 {
			t.Errorf("mode %d: logged in", mode)
		}
	}
}

func TestRefusedLoginBacksOff(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	var reads atomic.Int32
	s := newSender(t, srv, senderOpts{password: func() (string, error) { reads.Add(1); return "wrong", nil }})
	env := Envelope{From: user, To: []string{"friend@example.net"}}
	_, err := s.Send(context.Background(), env, message)
	se := asError(t, err)
	if se.Kind != LoginRefused || se.Code != 535 {
		t.Fatalf("error %v, kind %v", err, se.Kind)
	}
	if strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("error %q carries the server's wording", err)
	}
	_, err = s.Send(context.Background(), env, message)
	if se := asError(t, err); se.Kind != LoginRefused {
		t.Errorf("second try: %v", err)
	}
	if srv.Logins() != 1 || reads.Load() != 1 {
		t.Errorf("%d logins, %d password reads; the second try should not connect", srv.Logins(), reads.Load())
	}
	if len(srv.Messages()) != 0 {
		t.Error("sent")
	}

	// Once the wait is over, the next try reads the password again.
	s.mu.Lock()
	s.quietTill = time.Time{}
	s.mu.Unlock()
	s.Send(context.Background(), env, message)
	if reads.Load() != 2 || srv.Logins() != 2 {
		t.Errorf("%d reads, %d logins after the wait", reads.Load(), srv.Logins())
	}
	s.mu.Lock()
	wait := time.Until(s.quietTill)
	s.mu.Unlock()
	if wait < loginBackoffMin+loginBackoffMin/2 {
		t.Errorf("second wait %v, want it doubled", wait)
	}
}

// A login that works ends the pause after a refusal, even one that was
// under way when the refusal came: the password has been put right since.
func TestALoginThatWorksEndsThePause(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	var reads atomic.Int32
	asked := make(chan struct{})
	release := make(chan struct{})
	s := newSender(t, srv, senderOpts{password: func() (string, error) {
		switch reads.Add(1) {
		case 1:
			close(asked)
			<-release
			return password, nil
		case 2:
			return "wrong", nil
		}
		return password, nil
	}})
	env := Envelope{From: user, To: []string{"friend@example.net"}}
	ctx := context.Background()

	done := make(chan error, 1)
	go func() {
		_, err := s.Send(ctx, env, message)
		done <- err
	}()
	<-asked
	if _, err := s.Send(ctx, env, message); err == nil {
		t.Fatal("a wrong password was accepted")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the login under way: %v", err)
	}
	if _, err := s.Send(ctx, env, message); err != nil {
		t.Errorf("a login after one that worked: %v", err)
	}
	if n := len(srv.Messages()); n != 2 {
		t.Errorf("%d messages sent, want 2", n)
	}
}

func TestPasswordUnreadable(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	s := newSender(t, srv, senderOpts{password: func() (string, error) { return "", errors.New("no such file") }})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	if se := asError(t, err); se.Kind != Unsupported || se.Step != StepLogin {
		t.Errorf("error %v", err)
	}
	if len(srv.Commands()) != 0 {
		t.Error("connected")
	}
}

func TestRecipientsRefused(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	srv.RejectTo("nobody@example.net", 550)
	srv.RejectTo("later@example.net", 451)
	s := newSender(t, srv, senderOpts{})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"later@example.net", "friend@example.net", "nobody@example.net"}}, message)
	se := asError(t, err)
	if se.Kind != Refused || se.Step != StepTo || se.Code != 550 {
		t.Errorf("error %v, kind %v", err, se.Kind)
	}
	if !slices.Equal(se.Recipients, []string{"later@example.net", "nobody@example.net"}) {
		t.Errorf("recipients %q", se.Recipients)
	}
	if !strings.Contains(se.ServerText, "recipient rejected") {
		t.Errorf("server text %q", se.ServerText)
	}
	if strings.Contains(err.Error(), "@") {
		t.Errorf("error %q names an address", err)
	}
	if len(srv.Messages()) != 0 {
		t.Error("sent to the others")
	}
	if cmds := srv.Commands(); !slices.Contains(cmds, "RSET") || slices.Contains(cmds, "DATA") {
		t.Errorf("commands %q", cmds)
	}

	srv.RejectTo("nobody@example.net", 0)
	_, err = s.Send(context.Background(), Envelope{From: user, To: []string{"later@example.net"}}, message)
	if se := asError(t, err); se.Kind != Temporary {
		t.Errorf("temporary refusal: %v, kind %v", err, se.Kind)
	}
}

func TestSenderRefused(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	s := newSender(t, srv, senderOpts{})
	env := Envelope{From: user, To: []string{"friend@example.net"}}
	for code, kind := range map[int]Kind{553: Refused, 552: TooLarge, 451: Temporary} {
		srv.RejectFrom(code)
		_, err := s.Send(context.Background(), env, message)
		if se := asError(t, err); se.Kind != kind || se.Step != StepFrom || se.Code != code {
			t.Errorf("%d: error %v, kind %v", code, err, se.Kind)
		}
	}
}

func TestTooLargeForTheServer(t *testing.T) {
	srv := newServer(t, smtptest.Options{Size: 40})
	s := newSender(t, srv, senderOpts{})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	se := asError(t, err)
	if se.Kind != TooLarge || se.MaxSize != 40 {
		t.Errorf("error %v, kind %v, max %d", err, se.Kind, se.MaxSize)
	}
	for _, c := range srv.Commands() {
		if strings.HasPrefix(c, "MAIL") {
			t.Error("tried to send it")
		}
	}
}

func TestMessageRefused(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	srv.RejectData(554)
	s := newSender(t, srv, senderOpts{})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	se := asError(t, err)
	if se.Kind != Refused || se.Step != StepData || se.Code != 554 || se.ServerText != "5.7.1 message refused" {
		t.Errorf("error %v, kind %v, text %q", err, se.Kind, se.ServerText)
	}
}

func TestNoReplyToTheMessageIsUncertain(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	srv.DropData(true)
	s := newSender(t, srv, senderOpts{})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	if se := asError(t, err); se.Kind != Uncertain || se.Step != StepData {
		t.Errorf("error %v, kind %v", err, se.Kind)
	}
}

func TestDotsAndLineEndings(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	s := newSender(t, srv, senderOpts{})
	msg := []byte("Subject: dots\n\n.leading dot\n..two\nlast line without an end")
	if _, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, msg); err != nil {
		t.Fatal(err)
	}
	want := "Subject: dots\n\n.leading dot\n..two\nlast line without an end\n"
	if got := string(srv.Messages()[0].Data); got != want {
		t.Errorf("received %q", got)
	}
}

// SMTP forbids a carriage return or a line feed on its own, and a server
// that took one for the end of a line could be told that a message ends
// where it does not. Each goes out as a full line ending, so that a dot
// after one is a dot at the start of a line, and is sent as such.
func TestNoLoneCarriageReturnIsSent(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	s := newSender(t, srv, senderOpts{})
	msg := []byte("Subject: forwarded\r\n\r\nfirst\r.\rMAIL FROM:<someone@example.org>\r\nsecond\n.\nthird\r")
	if _, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, msg); err != nil {
		t.Fatal(err)
	}
	msgs := srv.Messages()
	if len(msgs) != 1 {
		t.Fatalf("the server took %d messages, want 1", len(msgs))
	}
	// The test server gives each line as ending in a line feed.
	want := "Subject: forwarded\n\nfirst\n.\nMAIL FROM:<someone@example.org>\nsecond\n.\nthird\n"
	if got := string(msgs[0].Data); got != want {
		t.Errorf("received %q,\n    want %q", got, want)
	}
}

func TestCanonical(t *testing.T) {
	clean := []byte("a\r\nb\r\n")
	if got := Canonical(clean); &got[0] != &clean[0] {
		t.Error("a message with nothing to change was copied")
	}
	for in, want := range map[string]string{
		"":           "",
		"\r":         "\r\n",
		"\n":         "\r\n",
		"a\rb":       "a\r\nb",
		"a\nb":       "a\r\nb",
		"a\r\r\nb":   "a\r\n\r\nb",
		"a\n\rb\r\n": "a\r\n\r\nb\r\n",
		"a\r\n\nb\r": "a\r\n\r\nb\r\n",
		"\r\n.\r\n":  "\r\n.\r\n",
	} {
		if got := string(Canonical([]byte(in))); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

func TestExtensionsUsedWhenNeeded(t *testing.T) {
	srv := newServer(t, smtptest.Options{EightBitMIME: true, SMTPUTF8: true})
	s := newSender(t, srv, senderOpts{})
	ctx := context.Background()
	if _, err := s.Send(ctx, Envelope{From: user, To: []string{"friend@example.net"}}, message); err != nil {
		t.Fatal(err)
	}
	eight := []byte("Subject: cafe\r\n\r\nCaf\xc3\xa9.\r\n")
	if _, err := s.Send(ctx, Envelope{From: user, To: []string{"friend@example.net"}}, eight); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, Envelope{From: user, To: []string{"josé@example.net"}}, message); err != nil {
		t.Fatal(err)
	}
	// A header field outside ASCII needs SMTPUTF8 as an address does; the
	// body of the message does not come into it.
	field := []byte("Subject: caf\xc3\xa9\r\n\r\nCafe.\r\n")
	if _, err := s.Send(ctx, Envelope{From: user, To: []string{"friend@example.net"}}, field); err != nil {
		t.Fatal(err)
	}
	msgs := srv.Messages()
	if len(msgs[0].Params) != 0 || !slices.Equal(msgs[1].Params, []string{"BODY=8BITMIME"}) ||
		!slices.Equal(msgs[2].Params, []string{"SMTPUTF8"}) || !slices.Equal(msgs[3].Params, []string{"BODY=8BITMIME", "SMTPUTF8"}) {
		t.Errorf("parameters %q, %q, %q, %q", msgs[0].Params, msgs[1].Params, msgs[2].Params, msgs[3].Params)
	}

	// A server without SMTPUTF8 is still given such a message, as servers
	// have long taken them.
	older := newServer(t, smtptest.Options{EightBitMIME: true})
	s = newSender(t, older, senderOpts{})
	if _, err := s.Send(ctx, Envelope{From: user, To: []string{"friend@example.net"}}, field); err != nil {
		t.Fatal(err)
	}
	if got := older.Messages()[0].Params; !slices.Equal(got, []string{"BODY=8BITMIME"}) {
		t.Errorf("parameters without SMTPUTF8 on offer: %q", got)
	}

	plain := newServer(t, smtptest.Options{})
	s = newSender(t, plain, senderOpts{})
	_, err := s.Send(ctx, Envelope{From: user, To: []string{"josé@example.net"}}, message)
	if se := asError(t, err); se.Kind != Unsupported {
		t.Errorf("address outside ASCII without SMTPUTF8: %v", err)
	}
	if len(plain.Messages()) != 0 {
		t.Error("sent")
	}
}

func TestBadAddressesNeverReachTheServer(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	s := newSender(t, srv, senderOpts{})
	ctx := context.Background()
	for _, tc := range []struct {
		env  Envelope
		step Step
	}{
		{Envelope{From: "a@example.org>\r\nRCPT TO:<b@example.net", To: []string{"friend@example.net"}}, StepFrom},
		{Envelope{From: user, To: []string{"friend@example.net\r\nDATA"}}, StepTo},
		{Envelope{From: user, To: []string{"no-at-sign"}}, StepTo},
		{Envelope{From: user, To: []string{"a b@example.net"}}, StepTo},
		{Envelope{From: user, To: []string{"@example.net"}}, StepTo},
		{Envelope{From: user, To: []string{strings.Repeat("a", 250) + "@example.net"}}, StepTo},
		{Envelope{From: user, To: []string{"bad\xffbyte@example.net"}}, StepTo},
		{Envelope{From: user}, StepTo},
	} {
		_, err := s.Send(ctx, tc.env, message)
		if se := asError(t, err); se.Kind != Refused || se.Step != tc.step {
			t.Errorf("%q: error %v", tc.env, err)
		}
	}
	if len(srv.Commands()) != 0 {
		t.Errorf("the server heard %q", srv.Commands())
	}
	// The null return path is allowed; the server decides.
	if _, err := s.Send(ctx, Envelope{From: "", To: []string{"friend@example.net"}}, message); err != nil {
		t.Errorf("empty return path: %v", err)
	}
}

func TestCancelBreaksOffAtOnce(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	release := srv.HoldData()
	defer release()
	s := newSender(t, srv, senderOpts{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.Send(ctx, Envelope{From: user, To: []string{"friend@example.net"}}, message)
		done <- err
	}()
	waitFor(t, func() bool { return slices.Contains(srv.Commands(), "DATA") })
	time.Sleep(50 * time.Millisecond) // the message is on its way
	cancel()
	select {
	case err := <-done:
		if se := asError(t, err); se.Kind != Uncertain {
			t.Errorf("error %v, kind %v", err, se.Kind)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send did not return after the request was cancelled")
	}
}

func TestCancelledStaysCancelled(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{s: &Sender{opts: Options{CommandTimeout: time.Minute}}, raw: a}
	c.watch(ctx)
	defer c.stop()
	cancel()
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.cancelled
	})
	// The next exchange's time limit must not undo the cancellation.
	c.deadline(time.Minute)
	done := make(chan error, 1)
	go func() {
		_, err := a.Read(make([]byte, 1))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("read succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a read after cancelling waited")
	}
}

func TestLoginNeedsTLS(t *testing.T) {
	a := &loginAuth{username: user, password: password}
	if _, _, err := a.Start(&smtp.ServerInfo{Name: "smtp.example.org", Auth: []string{"LOGIN"}}); err == nil {
		t.Error("LOGIN started without TLS")
	}
	if mech, _, err := a.Start(&smtp.ServerInfo{Name: "smtp.example.org", TLS: true, Auth: []string{"LOGIN"}}); err != nil || mech != "LOGIN" {
		t.Errorf("with TLS: %q, %v", mech, err)
	}
}

func TestSilentServerTimesOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	s, err := New(Options{Addr: ln.Addr().String(), TLS: TLSStartTLS, Password: func() (string, error) { return "", nil }, CommandTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	if se := asError(t, err); se.Kind != Unreachable || se.Step != StepConnect || !strings.Contains(err.Error(), "no answer in time") {
		t.Errorf("error %v, kind %v", err, se.Kind)
	}
	if time.Since(started) > 5*time.Second {
		t.Errorf("took %v", time.Since(started))
	}
}

func TestGreetingRefused(t *testing.T) {
	srv := newServer(t, smtptest.Options{})
	srv.Greet(554)
	s := newSender(t, srv, senderOpts{})
	_, err := s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	if se := asError(t, err); se.Kind != Refused || se.Step != StepConnect || se.Code != 554 {
		t.Errorf("error %v", err)
	}
}

func TestUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	s, err := New(Options{Addr: addr, Password: func() (string, error) { return "", nil }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Send(context.Background(), Envelope{From: user, To: []string{"friend@example.net"}}, message)
	if se := asError(t, err); se.Kind != Unreachable || se.Step != StepConnect {
		t.Errorf("error %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
