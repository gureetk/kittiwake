// Package pushtest provides a push server for tests.
package pushtest

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Request is one request an Endpoint received.
type Request struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   string
	At     time.Time
}

// Endpoint is an HTTPS server on the loopback interface that records what
// is posted to it. It accepts everything unless told otherwise with Reply.
type Endpoint struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []Request
	reply    func(n int, w http.ResponseWriter)
}

// NewEndpoint starts an endpoint that stops when the test ends.
func NewEndpoint(tb testing.TB) *Endpoint {
	tb.Helper()
	e := &Endpoint{}
	e.server = httptest.NewTLSServer(http.HandlerFunc(e.handle))
	tb.Cleanup(e.server.Close)
	return e
}

func (e *Endpoint) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	e.requests = append(e.requests, Request{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Header: r.Header.Clone(),
		Body:   string(body),
		At:     time.Now(),
	})
	n := len(e.requests)
	reply := e.reply
	e.mu.Unlock()

	if reply != nil {
		reply(n, w)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// Reply sets how the endpoint answers. reply is called for each request
// with its number, counting from 1.
func (e *Endpoint) Reply(reply func(n int, w http.ResponseWriter)) {
	e.mu.Lock()
	e.reply = reply
	e.mu.Unlock()
}

// Status makes the endpoint answer every request with code.
func (e *Endpoint) Status(code int) {
	e.Reply(func(_ int, w http.ResponseWriter) { w.WriteHeader(code) })
}

// Address returns an address on this endpoint for the given path and query,
// such as "/up123?up=1".
func (e *Endpoint) Address(pathAndQuery string) string { return e.server.URL + pathAndQuery }

// Host returns the endpoint as an entry for a list of allowed hosts.
func (e *Endpoint) Host() string { return e.server.Listener.Addr().String() }

// Certificate returns the endpoint's certificate, for clients that have to
// trust several servers.
func (e *Endpoint) Certificate() *x509.Certificate { return e.server.Certificate() }

// TLSConfig returns client settings that trust this endpoint and nothing
// else.
func (e *Endpoint) TLSConfig() *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(e.server.Certificate())
	return &tls.Config{RootCAs: roots}
}

// Requests returns what the endpoint has received so far.
func (e *Endpoint) Requests() []Request {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Request(nil), e.requests...)
}

// Close stops the endpoint early, so that connections to it are refused.
func (e *Endpoint) Close() { e.server.Close() }
