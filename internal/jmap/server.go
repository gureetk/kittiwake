// Package jmap is Kittiwake's JMAP server (RFC 8620): the session
// resource, signing in, the request envelope with its back-references, and
// the routing of method calls. The mail methods are registered on top of
// it.
//
// It listens for plain HTTP and expects a reverse proxy in front that
// serves TLS, since JMAP clients refuse to talk to a server without it. The
// addresses it hands out to clients come from the public address it is
// given, not from requests.
package jmap

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gureetk/kittiwake/internal/store"
)

// Capabilities this server knows.
const (
	CapCore = "urn:ietf:params:jmap:core"
	CapMail = "urn:ietf:params:jmap:mail"
)

// Limits are the ones the session resource announces and the server keeps
// to.
type Limits struct {
	MaxSizeUpload         int64
	MaxConcurrentUpload   int
	MaxSizeRequest        int64
	MaxConcurrentRequests int
	MaxCallsInRequest     int
	MaxObjectsInGet       int
	MaxObjectsInSet       int
}

// DefaultLimits suit one household's devices.
var DefaultLimits = Limits{
	MaxSizeUpload:         50 << 20,
	MaxConcurrentUpload:   4,
	MaxSizeRequest:        10 << 20,
	MaxConcurrentRequests: 8,
	MaxCallsInRequest:     32,
	MaxObjectsInGet:       1000,
	MaxObjectsInSet:       500,
}

// Account is one mail account the server offers.
type Account struct {
	// Name labels the account in logs, and Username is what a client signs
	// in with: the account's own address. Clients show it as the
	// account's name.
	Name     string
	Username string

	// Index is the account's part of the index. Devices sign in with the
	// passwords kept there.
	Index *store.Account

	// Capabilities holds the account's capability objects, by URI. The
	// methods registered for a capability fill it in.
	Capabilities map[string]any

	// Data is for the methods registered on the server: whatever they need
	// to serve the account.
	Data any

	// ReadOnly marks an account whose data cannot be changed.
	ReadOnly bool
}

// ID returns the account's JMAP id.
func (a *Account) ID() string { return a.Index.ID() }

// Options configures a Server.
type Options struct {
	// PublicURL is the address clients reach the server at, through the
	// reverse proxy, such as "https://mail.example.org". The addresses in
	// the session resource are made from it, and its path, if it has one,
	// is where the server's own paths begin.
	PublicURL string

	Accounts []*Account
	Limits   Limits

	// Logger receives one line per request at debug level and errors at
	// warning level. They name methods and status codes, never arguments,
	// results or credentials. It defaults to slog.Default.
	Logger *slog.Logger
}

// Server is a JMAP server.
type Server struct {
	public   *url.URL
	base     string // the path everything is under, without a trailing slash
	accounts []*Account
	limits   Limits
	log      *slog.Logger

	methods      map[string]method
	capabilities map[string]any // server-level capability objects
	extra        map[string]Handler
	streams      map[string]Handler

	requests chan struct{} // one per request being served
	failures *limiter

	// stall is how long a request may go without a byte of it arriving,
	// or an answer without a byte of it being taken. Tests lower it.
	stall time.Duration

	// answers is how many bytes of responses one request may hold before
	// its later calls are refused. Tests lower it.
	answers int64
}

// method is a registered method.
type method struct {
	capability string
	fn         MethodFunc
}

// MethodFunc carries out one method call for a signed-in user. It returns
// the response's arguments, or an error: a *MethodError to give the client,
// or any other to log, which the client sees as serverFail.
type MethodFunc func(ctx context.Context, call *Call) (any, error)

// New checks opts and returns a Server, with the methods of the core
// capability registered.
func New(opts Options) (*Server, error) {
	public, err := url.Parse(opts.PublicURL)
	switch {
	case err != nil || public.Host == "" || public.RawQuery != "" || public.Fragment != "" || public.User != nil:
		return nil, fmt.Errorf("jmap: %q is not an address the server can be reached at", opts.PublicURL)
	case public.Scheme != "https":
		return nil, errors.New("jmap: the public address must start with https://, since clients refuse JMAP without TLS")
	case len(opts.Accounts) == 0:
		return nil, errors.New("jmap: no accounts")
	}
	for _, a := range opts.Accounts {
		if a.Index == nil || a.Username == "" {
			return nil, errors.New("jmap: an account needs an index and a username")
		}
	}
	limits := opts.Limits
	if limits == (Limits{}) {
		limits = DefaultLimits
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		public:   public,
		base:     strings.TrimSuffix(public.Path, "/"),
		accounts: opts.Accounts,
		limits:   limits,
		log:      logger,
		methods:  make(map[string]method),
		extra:    make(map[string]Handler),
		streams:  make(map[string]Handler),
		requests: make(chan struct{}, limits.MaxConcurrentRequests),
		failures: newLimiter(failureBurst, failureEvery),
		stall:    stallLimit,
		answers:  maxAnswers,
	}
	s.capabilities = map[string]any{
		CapCore: map[string]any{
			"maxSizeUpload":         limits.MaxSizeUpload,
			"maxConcurrentUpload":   limits.MaxConcurrentUpload,
			"maxSizeRequest":        limits.MaxSizeRequest,
			"maxConcurrentRequests": limits.MaxConcurrentRequests,
			"maxCallsInRequest":     limits.MaxCallsInRequest,
			"maxObjectsInGet":       limits.MaxObjectsInGet,
			"maxObjectsInSet":       limits.MaxObjectsInSet,
			"collationAlgorithms":   []string{"i;ascii-numeric", "i;ascii-casemap", "i;unicode-casemap"},
		},
	}
	s.Register("Core/echo", CapCore, func(_ context.Context, call *Call) (any, error) {
		return call.Args, nil
	})
	return s, nil
}

// Register adds a method under a capability. The capability is announced
// in the session resource from then on, with capability as its object, and
// a request has to name it in "using" to call the method. Registering must
// be done before the server is in use.
func (s *Server) Register(name, capability string, fn MethodFunc) {
	s.methods[name] = method{capability: capability, fn: fn}
	if _, ok := s.capabilities[capability]; !ok {
		s.capabilities[capability] = map[string]any{}
	}
}

// Handler serves an HTTP request from a signed-in user, such as a
// download.
type Handler func(w http.ResponseWriter, r *http.Request, u *User)

// Handle adds an HTTP endpoint for signed-in users. pattern is as for
// http.ServeMux, with a method and a path below the server's own path, as
// in "GET /jmap/download/{account}/{blob}/{name}". It must be called
// before Handler.
func (s *Server) Handle(pattern string, h Handler) {
	method, path, _ := strings.Cut(pattern, " ")
	s.extra[method+" "+s.base+path] = h
}

// HandleStream adds an HTTP endpoint for signed-in users whose answer
// stays open, such as an event source. Unlike one added with Handle, it
// does not count against the requests a client may have under way, so
// the handler has to limit itself. pattern is as for Handle.
func (s *Server) HandleStream(pattern string, h Handler) {
	method, path, _ := strings.Cut(pattern, " ")
	s.streams[method+" "+s.base+path] = h
}

// SetCapability sets the server-level object announced for a capability.
func (s *Server) SetCapability(capability string, object any) { s.capabilities[capability] = object }

// Limits returns the limits the server keeps to.
func (s *Server) Limits() Limits { return s.limits }

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/jmap", s.authed(s.serveSession))
	if s.base != "" {
		mux.HandleFunc("GET "+s.base+"/.well-known/jmap", s.authed(s.serveSession))
	}
	mux.HandleFunc("GET "+s.base+"/jmap/session", s.authed(s.serveSession))
	mux.HandleFunc("POST "+s.base+"/jmap/api", s.authed(s.serveAPI))
	for pattern, h := range s.extra {
		mux.HandleFunc(pattern, s.authed(h))
	}
	for pattern, h := range s.streams {
		mux.HandleFunc(pattern, s.signedIn(h))
	}
	return headers(s.guarded(mux))
}

// headers sets what every answer carries: nothing is to be cached by the
// proxy or the client, and nothing is to be guessed about content types.
func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// guarded reports a handler that panics.
//
// net/http would catch the panic itself, and say so only to the server's
// own log, which Kittiwake keeps at debug level because most of what goes
// there is noise from the network. A handler that crashes is not noise.
// The line names the method and the pattern of the path, never the path,
// which may hold the name of a file. The connection is closed as net/http
// would close it, since there is no telling how much of an answer has gone.
func (s *Server) guarded(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			p := recover()
			if p == nil {
				return
			}
			if p != http.ErrAbortHandler {
				s.log.Error("a request failed", "method", r.Method, "path", r.Pattern, "panic", fmt.Sprint(p))
				s.log.Debug("where the request failed", "stack", string(debug.Stack()))
			}
			panic(http.ErrAbortHandler)
		}()
		next.ServeHTTP(w, r)
	})
}

// stallLimit is how long a client may take over nothing: sending no byte
// of a request it has begun, or taking none of an answer. A request that
// is slow but moving is never cut short, whatever its size. Past the limit
// the connection is closed, and with it the request gives back its place
// among the requests under way and whatever connection to the mail server
// it held. A reverse proxy in front usually gives up sooner than this.
const stallLimit = 2 * time.Minute

// paceChunk is how much of an answer is handed over at a time, each piece
// with the full time to go: a large answer on a slow line is many pieces.
const paceChunk = 32 << 10

// paced holds a request and its answer to the stall limit.
func (s *Server) paced(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func()) {
	rc := http.NewResponseController(w)
	r.Body = &pacedBody{ReadCloser: r.Body, rc: rc, limit: s.stall}
	return &pacedWriter{ResponseWriter: w, rc: rc, limit: s.stall}, func() {
		// What is left of the answer is sent after the handler returns,
		// which may be long after it last wrote. net/http takes the limits
		// off the connection again before the next request.
		_ = rc.SetWriteDeadline(time.Now().Add(s.stall))
	}
}

// pacedBody is a request's body, each read of which has the stall limit to
// bring something.
type pacedBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	limit time.Duration
}

func (b *pacedBody) Read(p []byte) (int, error) {
	_ = b.rc.SetReadDeadline(time.Now().Add(b.limit))
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		// Past the end of the body net/http is reading on, to see whether
		// the client is still there, and would take a time that runs out
		// for the client going away.
		_ = b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// pacedWriter is an answer, each piece of which has the stall limit to be
// taken.
type pacedWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	limit time.Duration
}

func (w *pacedWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		piece := p[:min(len(p), paceChunk)]
		_ = w.rc.SetWriteDeadline(time.Now().Add(w.limit))
		n, err := w.ResponseWriter.Write(piece)
		written += n
		if err != nil {
			return written, err
		}
		p = p[len(piece):]
	}
	return written, nil
}

// Flush and Unwrap let a handler, and http.ResponseController, reach what
// the answer underneath can do.
func (w *pacedWriter) Flush()                      { _ = w.rc.Flush() }
func (w *pacedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// apiPath and the others are the server's addresses, as clients are told
// them.
func (s *Server) address(path string) string {
	u := *s.public
	u.Path = s.base + path
	return u.String()
}

// User is who a request comes from: the account signed in to, and the
// device.
type User struct {
	account *Account
	device  string
}

// Device returns the name of the device the user signed in with.
func (u *User) Device() string { return u.device }

// Accounts returns the accounts the user may use.
func (u *User) Accounts() []*Account { return []*Account{u.account} }

// Account returns the account with the given id if the user may use it.
func (u *User) Account(id string) (*Account, bool) {
	if u.account.ID() == id {
		return u.account, true
	}
	return nil, false
}

// signedIn runs next for a request that signs in correctly, and answers
// 401 otherwise.
func (s *Server) signedIn(next Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if u, ok := s.signIn(w, r); ok {
			next(w, r, u)
		}
	}
}

// authed runs next for a request that signs in correctly, once one of the
// request slots is free, and answers 401 for one that does not. The
// request and its answer are held to the stall limit, so that a client
// that stops halfway does not keep the slot.
func (s *Server) authed(next Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := s.signIn(w, r)
		if !ok {
			return
		}
		select {
		case s.requests <- struct{}{}:
			defer func() { <-s.requests }()
		case <-r.Context().Done():
			return
		case <-time.After(requestQueueWait):
			writeProblem(w, problemLimit("maxConcurrentRequests", "too many requests at once"))
			return
		}
		w, done := s.paced(w, r)
		defer done()
		next(w, r, u)
	}
}

// requestQueueWait is how long a request waits for one of the others to
// finish before it is refused.
const requestQueueWait = 30 * time.Second

// signIn checks a request's credentials: HTTP Basic with the account's
// username and a device password, or the device password alone as a bearer
// token. On failure it answers the request itself.
//
// A right password always gets in. Failures are limited: past the limit
// they get "429 Too Many Requests" and no log line, so that a device left
// with an old password cannot fill the log, nor keep other devices out.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request) (*User, bool) {
	username, password, ok := credentials(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="Kittiwake", charset="UTF-8"`)
		http.Error(w, "sign-in required", http.StatusUnauthorized)
		return nil, false
	}
	for _, a := range s.accounts {
		if username != "" && !strings.EqualFold(username, a.Username) {
			continue
		}
		device, found, err := a.Index.CheckPassword(r.Context(), password)
		if err != nil {
			s.log.Warn("checking a sign-in failed", "account", a.Name, "error", err)
			http.Error(w, "the server could not check the sign-in", http.StatusInternalServerError)
			return nil, false
		}
		if found {
			return &User{account: a, device: device}, true
		}
	}
	if !s.failures.take() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many failed sign-ins; try again later", http.StatusTooManyRequests)
		return nil, false
	}
	s.log.Warn("a sign-in was refused", "remote", r.RemoteAddr)
	w.Header().Set("WWW-Authenticate", `Basic realm="Kittiwake", charset="UTF-8"`)
	http.Error(w, "the username or password is wrong", http.StatusUnauthorized)
	return nil, false
}

// credentials reads the username and password from a request. A bearer
// token is a password without a username.
func credentials(r *http.Request) (username, password string, ok bool) {
	auth := r.Header.Get("Authorization")
	scheme, value, _ := strings.Cut(auth, " ")
	switch strings.ToLower(scheme) {
	case "basic":
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
		if err != nil {
			return "", "", false
		}
		username, password, ok = strings.Cut(string(raw), ":")
		return username, password, ok && username != "" && password != ""
	case "bearer":
		password = strings.TrimSpace(value)
		return "", password, password != ""
	}
	return "", "", false
}

// Failed sign-ins are allowed in a burst of failureBurst, then one every
// failureEvery. A device password cannot be guessed at any rate, so this is
// only to keep a misconfigured client or a scan from filling the log and
// keeping the server busy.
const (
	failureBurst = 10
	failureEvery = 6 * time.Second
)

// limiter is a token bucket for failed sign-ins, shared by all clients.
type limiter struct {
	mu     sync.Mutex
	tokens float64
	burst  float64
	every  time.Duration
	last   time.Time
}

func newLimiter(burst int, every time.Duration) *limiter {
	return &limiter{tokens: float64(burst), burst: float64(burst), every: every, last: time.Now()}
}

func (l *limiter) refill() {
	now := time.Now()
	l.tokens = min(l.burst, l.tokens+float64(now.Sub(l.last))/float64(l.every))
	l.last = now
}

// take uses up a token for a failed sign-in, and reports false if there
// was none left.
func (l *limiter) take() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill()
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// session builds the session resource for a user (RFC 8620, section 2).
func (s *Server) session(u *User) map[string]any {
	accounts := map[string]any{}
	primary := map[string]any{}
	a := u.account
	caps := map[string]any{}
	for c, obj := range a.Capabilities {
		caps[c] = obj
	}
	accounts[a.ID()] = map[string]any{
		"name":                a.Username,
		"isPersonal":          true,
		"isReadOnly":          a.ReadOnly,
		"accountCapabilities": caps,
	}
	for c := range caps {
		primary[c] = a.ID()
	}
	session := map[string]any{
		"capabilities":    s.capabilities,
		"accounts":        accounts,
		"primaryAccounts": primary,
		"username":        a.Username,
		"apiUrl":          s.address("/jmap/api"),
		"downloadUrl":     s.address("/jmap/download/") + "{accountId}/{blobId}/{name}?type={type}",
		"uploadUrl":       s.address("/jmap/upload/") + "{accountId}/",
		"eventSourceUrl":  s.address("/jmap/eventsource") + "?types={types}&closeafter={closeafter}&ping={ping}",
	}
	session["state"] = sessionState(session)
	return session
}

// sessionState is a short hash of the session resource, which changes
// whenever the resource does.
func sessionState(session map[string]any) string {
	b, _ := json.Marshal(session) // map keys are sorted, so this is stable
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func (s *Server) serveSession(w http.ResponseWriter, r *http.Request, u *User) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.session(u))
}

// usingAll reports whether every capability in want is in using.
func usingAll(using []string, want ...string) bool {
	for _, w := range want {
		if !slices.Contains(using, w) {
			return false
		}
	}
	return true
}
