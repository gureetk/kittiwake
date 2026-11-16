package push

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/pushtest"
)

// secretPath and secretQuery stand for the parts of a push address that
// must never show up in an error.
const (
	secretPath  = "/upS3cretTopicName"
	secretQuery = "up=1&key=S3cretQueryValue"
)

// address returns a push address on e, secret parts included.
func address(e *pushtest.Endpoint) string { return e.Address(secretPath + "?" + secretQuery) }

// endpoint starts a push server that answers as reply says, or accepts
// everything if reply is nil.
func endpoint(t *testing.T, reply func(n int, w http.ResponseWriter)) *pushtest.Endpoint {
	t.Helper()
	e := pushtest.NewEndpoint(t)
	e.Reply(reply)
	return e
}

// sender returns a Sender that trusts the endpoints, is allowed to post to
// them and does not wait between attempts.
func sender(t *testing.T, endpoints ...*pushtest.Endpoint) *Sender {
	t.Helper()
	roots := x509.NewCertPool()
	var hosts []string
	for _, e := range endpoints {
		roots.AddCert(e.Certificate())
		hosts = append(hosts, e.Host())
	}
	s, err := NewSender(Options{AllowedHosts: hosts, TLSConfig: &tls.Config{RootCAs: roots}})
	if err != nil {
		t.Fatal(err)
	}
	s.waits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	s.jitter = func(d time.Duration) time.Duration { return d }
	return s
}

func status(code int) func(int, http.ResponseWriter) {
	return func(_ int, w http.ResponseWriter) { w.WriteHeader(code) }
}

// leaks fails the test if err gives away part of the address.
func leaks(t *testing.T, err error) {
	t.Helper()
	for _, secret := range []string{"S3cret", secretPath, secretQuery} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error contains part of the address: %v", err)
		}
	}
}

func TestSendPostsTheMessage(t *testing.T) {
	e := endpoint(t, nil)
	msg := Message{URL: address(e), Body: []byte("hello"), ContentType: "text/plain", TTL: 90 * time.Second}
	if err := sender(t, e).Send(context.Background(), msg, nil); err != nil {
		t.Fatal(err)
	}

	seen := e.Requests()
	if len(seen) != 1 {
		t.Fatalf("%d requests, want 1", len(seen))
	}
	got := seen[0]
	if got.Method != "POST" || got.Path != secretPath || got.Query != secretQuery || got.Body != "hello" {
		t.Errorf("got %s %s?%s with body %q", got.Method, got.Path, got.Query, got.Body)
	}
	for name, want := range map[string]string{"TTL": "90", "Content-Type": "text/plain", "User-Agent": "Kittiwake"} {
		if got := got.Header.Get(name); got != want {
			t.Errorf("header %s = %q, want %q", name, got, want)
		}
	}
}

func TestSendPassesExtraHeadersAndKeepsThemToItself(t *testing.T) {
	const token = "tk_S3cretAccessToken"
	e := endpoint(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			w.WriteHeader(http.StatusCreated)
			return
		}
		// A server that repeats the credential it was given.
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "token "+token+" may not write to this topic")
	})
	msg := Message{
		URL:     address(e),
		Header:  http.Header{"Authorization": {"Bearer " + token}, "X-Firebase": {"no"}},
		Secrets: []string{token},
	}
	s := sender(t, e)
	if err := s.Send(context.Background(), msg, nil); err != nil {
		t.Fatal(err)
	}
	got := e.Requests()[0]
	if auth := got.Header.Get("Authorization"); auth != "Bearer "+token {
		t.Errorf("Authorization = %q", auth)
	}
	if got.Header.Get("X-Firebase") != "no" {
		t.Errorf("X-Firebase = %q, want no", got.Header.Get("X-Firebase"))
	}
	// Without a time to live, the request does not claim one.
	if _, ok := got.Header["Ttl"]; ok {
		t.Errorf("TTL = %q, want no such header", got.Header.Get("TTL"))
	}

	err := s.Send(context.Background(), msg, nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.Status != http.StatusForbidden {
		t.Fatalf("got %v, want a failure with status 403", err)
	}
	if failure.Detail != "" || strings.Contains(err.Error(), token) {
		t.Errorf("the failure repeats the credential: %#v", failure)
	}
}

func TestSendAcceptsAnySuccessStatus(t *testing.T) {
	for _, code := range []int{200, 201, 202, 204} {
		e := endpoint(t, status(code))
		if err := sender(t, e).Send(context.Background(), Message{URL: address(e)}, nil); err != nil {
			t.Errorf("status %d: %v", code, err)
		}
	}
}

func TestSendTriesAgainAfterATemporaryFailure(t *testing.T) {
	for _, code := range []int{408, 429, 500, 502, 503, 507} {
		e := endpoint(t, func(n int, w http.ResponseWriter) {
			if n < 3 {
				w.WriteHeader(code)
				return
			}
			w.WriteHeader(http.StatusCreated)
		})
		var warned int
		err := sender(t, e).Send(context.Background(), Message{URL: address(e)}, func(err error, _ time.Duration) {
			warned++
			leaks(t, err)
		})
		if err != nil {
			t.Errorf("status %d: %v", code, err)
		}
		if n := len(e.Requests()); n != 3 || warned != 2 {
			t.Errorf("status %d: %d requests and %d warnings, want 3 and 2", code, n, warned)
		}
	}
}

func TestSendGivesUpAfterAFewAttempts(t *testing.T) {
	e := endpoint(t, status(http.StatusServiceUnavailable))
	err := sender(t, e).Send(context.Background(), Message{URL: address(e)}, nil)

	var failure *Error
	if !errors.As(err, &failure) || failure.Status != 503 || !failure.Temporary {
		t.Fatalf("got %v, want a temporary failure with status 503", err)
	}
	if n := len(e.Requests()); n != 4 {
		t.Errorf("%d requests, want the first and three more", n)
	}
	leaks(t, err)
}

func TestSendDoesNotRepeatAHopelessRequest(t *testing.T) {
	tests := []struct {
		code int
		gone bool
	}{
		{400, false}, {401, false}, {403, false}, {413, false},
		{404, true}, {410, true},
	}
	for _, tt := range tests {
		e := endpoint(t, status(tt.code))
		err := sender(t, e).Send(context.Background(), Message{URL: address(e)}, nil)

		var failure *Error
		if !errors.As(err, &failure) || failure.Status != tt.code || failure.Temporary || failure.Gone != tt.gone {
			t.Errorf("status %d: got %#v, want a lasting failure with Gone = %v", tt.code, err, tt.gone)
		}
		if n := len(e.Requests()); n != 1 {
			t.Errorf("status %d: %d requests, want 1", tt.code, n)
		}
		leaks(t, err)
	}
}

func TestSendNeverFollowsARedirect(t *testing.T) {
	elsewhere := endpoint(t, nil)
	for _, code := range []int{301, 302, 303, 307, 308} {
		e := endpoint(t, func(_ int, w http.ResponseWriter) {
			w.Header().Set("Location", address(elsewhere))
			w.WriteHeader(code)
		})
		// Even a redirect to a host that is allowed is not followed.
		err := sender(t, e, elsewhere).Send(context.Background(), Message{URL: address(e)}, nil)

		var failure *Error
		if !errors.As(err, &failure) || failure.Status != code || failure.Temporary {
			t.Errorf("status %d: got %v, want a lasting failure", code, err)
		} else if !strings.Contains(err.Error(), "redirect") {
			t.Errorf("status %d: the error does not say it was a redirect: %v", code, err)
		}
		if n := len(e.Requests()); n != 1 {
			t.Errorf("status %d: %d requests, want 1", code, n)
		}
		leaks(t, err)
	}
	if n := len(elsewhere.Requests()); n != 0 {
		t.Errorf("%d requests reached the redirect's target, want none", n)
	}
}

func TestSendRefusesAHostThatIsNotAllowed(t *testing.T) {
	e := endpoint(t, nil)
	other := endpoint(t, nil)
	s := sender(t, e) // trusts and allows e only

	err := s.Send(context.Background(), Message{URL: address(other)}, nil)
	var refused *HostError
	if !errors.As(err, &refused) || refused.Host != other.Host() {
		t.Fatalf("got %v, want a refusal naming %s", err, other.Host())
	}
	if n := len(other.Requests()); n != 0 {
		t.Errorf("%d requests reached a host that is not allowed", n)
	}
	leaks(t, err)
}

func TestSendReportsAServerThatIsDown(t *testing.T) {
	e := endpoint(t, nil)
	s := sender(t, e)
	e.Close()

	var warned int
	err := s.Send(context.Background(), Message{URL: address(e)}, func(err error, _ time.Duration) {
		warned++
		leaks(t, err)
	})
	var failure *Error
	if !errors.As(err, &failure) || failure.Status != 0 || !failure.Temporary {
		t.Fatalf("got %v, want a temporary failure without a status", err)
	}
	if warned != 3 {
		t.Errorf("%d further attempts, want 3", warned)
	}
	if !strings.Contains(err.Error(), "no answer from the push server") {
		t.Errorf("unhelpful error: %v", err)
	}
	leaks(t, err)
}

func TestSendGivesAServerOnlySoLong(t *testing.T) {
	release := make(chan struct{})
	e := endpoint(t, func(int, http.ResponseWriter) {
		<-release
	})
	defer close(release)
	s := sender(t, e)
	s.client.Timeout = 50 * time.Millisecond
	s.waits = nil

	err := s.Send(context.Background(), Message{URL: address(e)}, nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.Status != 0 || !failure.Temporary {
		t.Fatalf("got %v, want a temporary failure without a status", err)
	}
	leaks(t, err)
}

func TestSendStopsWhenCancelled(t *testing.T) {
	e := endpoint(t, status(http.StatusServiceUnavailable))
	s := sender(t, e)
	s.waits = []time.Duration{time.Hour}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Send(ctx, Message{URL: address(e)}, func(error, time.Duration) { cancel() })
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("no error after being cancelled")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send kept waiting after it was cancelled")
	}
	if n := len(e.Requests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestSendHonoursRetryAfter(t *testing.T) {
	e := endpoint(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	var waits []time.Duration
	begin := time.Now()
	err := sender(t, e).Send(context.Background(), Message{URL: address(e)}, func(_ error, wait time.Duration) {
		waits = append(waits, wait)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != time.Second {
		t.Errorf("waits = %v, want the one second the server asked for", waits)
	}
	if took := time.Since(begin); took < time.Second {
		t.Errorf("tried again after %s, sooner than the server asked", took)
	}
}

func TestSendReportsWhatTheServerAskedFor(t *testing.T) {
	e := endpoint(t, func(_ int, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	s := sender(t, e)
	s.waits = nil

	err := s.Send(context.Background(), Message{URL: address(e)}, nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.RetryAfter != 2*time.Minute {
		t.Fatalf("got %#v, want RetryAfter of two minutes", err)
	}
}

func TestErrorKeepsTheServersWordsUnlessTheyQuoteTheAddress(t *testing.T) {
	const explanation = `{"error":"topic is reserved"}`
	e := endpoint(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, explanation+"\n")
	})
	err := sender(t, e).Send(context.Background(), Message{URL: address(e)}, nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.Detail != explanation {
		t.Errorf("got %#v, want the detail %q", err, explanation)
	}

	e = endpoint(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "cannot publish to "+secretPath)
	})
	err = sender(t, e).Send(context.Background(), Message{URL: address(e)}, nil)
	if !errors.As(err, &failure) || failure.Detail != "" {
		t.Errorf("got %#v, want no detail because it quotes the address", err)
	}

	// The secret part alone, as a server might quote a topic name.
	e = endpoint(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"topic":"`+strings.TrimPrefix(secretPath, "/")+`"}`)
	})
	err = sender(t, e).Send(context.Background(), Message{URL: address(e)}, nil)
	if !errors.As(err, &failure) || failure.Detail != "" {
		t.Errorf("got %#v, want no detail because it quotes the secret part of the address", err)
	}

	long := strings.Repeat("x", 10*detailLimit)
	e = endpoint(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, long)
	})
	err = sender(t, e).Send(context.Background(), Message{URL: address(e)}, nil)
	if !errors.As(err, &failure) || len(failure.Detail) != detailLimit {
		t.Errorf("detail is %d bytes long, want it cut to %d", len(failure.Detail), detailLimit)
	}
}

func TestCheck(t *testing.T) {
	s, err := NewSender(Options{AllowedHosts: []string{"ntfy.example.org", "push.example.org:8443", "192.0.2.10", "[2001:db8::1]:8443"}})
	if err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		"https://ntfy.example.org/up123?up=1",
		"https://ntfy.example.org:443/up123",
		"https://NTFY.Example.ORG/up123",
		"https://ntfy.example.org./up123",
		"https://push.example.org:8443/up123",
		"https://192.0.2.10/up123",
		"https://[2001:db8::1]:8443/up123",
		"https://[2001:DB8:0:0::1]:8443/up123",
	}
	for _, address := range allowed {
		if err := s.Check(address); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}

	refused := []struct {
		address string
		want    string
	}{
		{"http://ntfy.example.org/up123", "https://"},
		{"ntfy.example.org/up123", "https://"},
		{"https://user:pass@ntfy.example.org/up123", "user name or password"},
		{"https://token@ntfy.example.org/up123", "user name or password"},
		{"https://other.example.org/up123", "not on the list"},
		{"https://ntfy.example.org.evil.example/up123", "not on the list"},
		{"https://ntfy.example.org:8443/up123", "not on the list"},
		{"https://push.example.org/up123", "not on the list"},
		{"https://192.0.2.11/up123", "not on the list"},
		{"https://[2001:db8::2]:8443/up123", "not on the list"},
		{"https:///up123", "not a valid address"},
		{"https://[::1/up123", "not a valid address"},
		{"https://ntfy.example.org/up 123\x7f", "not a valid address"},
		{"", "https://"},
	}
	for _, tt := range refused {
		err := s.Check(tt.address)
		if err == nil {
			t.Errorf("%q was allowed", tt.address)
			continue
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: error %q does not mention %q", tt.address, err, tt.want)
		}
		if strings.Contains(err.Error(), "up123") || strings.Contains(err.Error(), "up 123") {
			t.Errorf("%q: the error quotes the address: %v", tt.address, err)
		}
	}
}

func TestNothingIsAllowedByDefault(t *testing.T) {
	s, err := NewSender(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Check("https://ntfy.example.org/up123"); err == nil {
		t.Error("a host was allowed without being listed")
	}
}

func TestNewSenderRejectsABadHostList(t *testing.T) {
	if _, err := NewSender(Options{AllowedHosts: []string{"ntfy.example.org", "https://ntfy.example.org"}}); err == nil {
		t.Error("an entry with a scheme was accepted")
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, time.January, 2, 15, 4, 5, 0, time.UTC)
	tests := []struct {
		value string
		want  time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"30", 30 * time.Second},
		{"-5", 0},
		{"soon", 0},
		{"Fri, 02 Jan 2026 15:05:05 GMT", time.Minute},
		{"Fri, 02 Jan 2026 15:00:00 GMT", 0},
	}
	for _, tt := range tests {
		if got := retryAfter(tt.value, now); got != tt.want {
			t.Errorf("retryAfter(%q) = %s, want %s", tt.value, got, tt.want)
		}
	}
}
