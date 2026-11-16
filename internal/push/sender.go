// Package push delivers push messages over HTTPS.
//
// A Sender posts only to hosts it has been told about, never follows a
// redirect, and tries a failed delivery a few more times before giving up.
//
// The address a message is posted to is a secret: anyone who knows it can
// post to it too. Nothing this package returns or reports contains one. An
// error names at most the host, which is no more than the list of allowed
// hosts already says.
package push

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// requestTimeout bounds one attempt, from connecting to the last byte
	// of the answer.
	requestTimeout = 30 * time.Second

	// maxWait bounds how long Send waits before another attempt, whatever
	// the push server asks for.
	maxWait = time.Minute

	// detailLimit is how much of a push server's answer is kept for debug
	// logs.
	detailLimit = 300
)

// defaultWaits are the pauses between attempts. A message that is still
// undelivered after the last one is dropped: for the messages Kittiwake
// sends, the next one makes up for it.
var defaultWaits = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// Options configures a Sender.
type Options struct {
	// AllowedHosts lists the hosts messages may be posted to, each in a
	// form ParseHost accepts. Every other host is refused, and an empty
	// list refuses them all.
	AllowedHosts []string

	// Waits replaces the pauses between attempts, and with them the number
	// of attempts: one more than there are pauses. Nil keeps the default.
	// Tests shorten them.
	Waits []time.Duration

	// TLSConfig replaces the default TLS settings. It exists for tests,
	// which have to trust a throwaway certificate.
	TLSConfig *tls.Config
}

// A Sender posts push messages. It is safe for use by several goroutines.
type Sender struct {
	allowed map[string]bool
	client  *http.Client
	waits   []time.Duration
	jitter  func(time.Duration) time.Duration
}

// NewSender checks opts and returns a Sender.
func NewSender(opts Options) (*Sender, error) {
	allowed := make(map[string]bool)
	for _, entry := range opts.AllowedHosts {
		key, err := ParseHost(entry)
		if err != nil {
			return nil, err
		}
		allowed[key] = true
	}

	tlsConfig := &tls.Config{}
	if opts.TLSConfig != nil {
		tlsConfig = opts.TLSConfig.Clone()
	}
	if tlsConfig.MinVersion == 0 {
		tlsConfig.MinVersion = tls.VersionTLS12
	}
	waits := defaultWaits
	if opts.Waits != nil {
		waits = opts.Waits
	}
	return &Sender{
		allowed: allowed,
		client: &http.Client{
			Timeout: requestTimeout,
			Transport: &http.Transport{
				Proxy:                  http.ProxyFromEnvironment,
				DialContext:            (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
				TLSClientConfig:        tlsConfig,
				TLSHandshakeTimeout:    15 * time.Second,
				ResponseHeaderTimeout:  20 * time.Second,
				ForceAttemptHTTP2:      true,
				MaxResponseHeaderBytes: 64 << 10,
				MaxIdleConns:           4,
				IdleConnTimeout:        90 * time.Second,
			},
			// A redirect could lead anywhere, including to a host that is
			// not allowed, so none is followed.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		waits:  waits,
		jitter: jitter,
	}, nil
}

// jitter changes d by up to a fifth either way.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// Message is one push message.
type Message struct {
	// URL is the address to post to. It is a secret.
	URL string

	// Body is the content, sent as it is.
	Body []byte

	// ContentType says what Body is. It may be empty.
	ContentType string

	// Header holds further request headers, such as a credential. They are
	// sent as they are and never reported.
	Header http.Header

	// TTL asks the push server to keep the message this long for a device
	// that is offline. Zero leaves the request without a TTL header, for
	// servers that do not use one.
	TTL time.Duration

	// Secrets lists further strings that must stay out of anything Send
	// reports, besides the address: a credential in Header, say, or a secret
	// name carried in Body. A push server's answer that repeats one is
	// thrown away.
	Secrets []string
}

// Check reports whether a message may be posted to address. It must be an
// https address on an allowed host with no user name or password in it.
func (s *Sender) Check(address string) error {
	u, err := url.Parse(address)
	if err != nil {
		// The parser's message quotes its input, which is a secret.
		return errors.New("it is not a valid address")
	}
	return s.check(u)
}

func (s *Sender) check(u *url.URL) error {
	switch {
	case u.Scheme != "https":
		return errors.New("it must start with https://")
	case u.Host == "":
		return errors.New("it is not a valid address")
	case u.User != nil:
		return errors.New("it must not contain a user name or password")
	}
	key, err := hostKey(u)
	if err != nil {
		return errors.New("it is not a valid address")
	}
	if !s.allowed[key] {
		return &HostError{Host: u.Host}
	}
	return nil
}

// HostError says that an address points at a host that is not allowed.
type HostError struct {
	Host string // as written in the address, with its port if it had one
}

func (e *HostError) Error() string {
	return fmt.Sprintf("its host %s is not on the list of allowed hosts", e.Host)
}

// Error is a delivery that failed.
type Error struct {
	// Status is the push server's answer, or zero if there was none.
	Status int

	// Gone means the push server no longer knows the address, so nothing
	// sent to it will arrive.
	Gone bool

	// Temporary means the same message might get through later.
	Temporary bool

	// RetryAfter is how long the push server asked to be left alone, if it
	// said.
	RetryAfter time.Duration

	// Detail is the start of the push server's answer. It is text from
	// outside, meant for debug logs only.
	Detail string

	cause string // why there was no answer
}

func (e *Error) Error() string {
	switch {
	case e.Status == 0:
		return "no answer from the push server: " + e.cause
	case e.Gone:
		return fmt.Sprintf("the push server no longer knows this address (status %d)", e.Status)
	case e.Status >= 300 && e.Status < 400:
		return fmt.Sprintf("the push server answered with a redirect (status %d), and redirects are never followed", e.Status)
	case e.Status == http.StatusTooManyRequests:
		return fmt.Sprintf("the push server is turning messages away for now (status %d)", e.Status)
	default:
		return fmt.Sprintf("the push server answered with status %d", e.Status)
	}
}

// Send posts msg and returns nil once the push server has accepted it.
//
// A failure that may pass, such as a network error or a busy server, is
// followed by another attempt after each of a few growing waits. retrying,
// if not nil, is called before each wait. Send returns the last error when
// the attempts run out, when a failure is not worth repeating, or when ctx
// is cancelled.
func (s *Sender) Send(ctx context.Context, msg Message, retrying func(err error, wait time.Duration)) error {
	for attempt := 0; ; attempt++ {
		err := s.post(ctx, msg)
		if err == nil {
			return nil
		}
		var failure *Error
		if !errors.As(err, &failure) || !failure.Temporary || attempt >= len(s.waits) || ctx.Err() != nil {
			return err
		}

		wait := min(max(s.jitter(s.waits[attempt]), failure.RetryAfter), maxWait)
		if retrying != nil {
			retrying(err, wait)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}

// post makes one attempt.
func (s *Sender) post(ctx context.Context, msg Message) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, msg.URL, bytes.NewReader(msg.Body))
	if err != nil {
		return errors.New("it is not a valid address")
	}
	// The check runs on the URL the request will really use.
	if err := s.check(req.URL); err != nil {
		return err
	}
	for name, values := range msg.Header {
		req.Header[http.CanonicalHeaderKey(name)] = values
	}
	if msg.TTL > 0 {
		req.Header.Set("TTL", strconv.FormatInt(int64(msg.TTL/time.Second), 10))
	}
	req.Header.Set("User-Agent", "Kittiwake")
	if msg.ContentType != "" {
		req.Header.Set("Content-Type", msg.ContentType)
	}
	secrets := append(addressSecrets(req.URL), msg.Secrets...)

	resp, err := s.client.Do(req)
	if err != nil {
		return &Error{Temporary: true, cause: describe(err, secrets)}
	}
	defer resp.Body.Close()
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, detailLimit))
	// Reading the rest lets the connection be used again. The limit keeps a
	// misbehaving server from making that expensive.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	failure := &Error{Status: resp.StatusCode, Detail: strings.TrimSpace(string(detail))}
	if mentions(failure.Detail, secrets) {
		failure.Detail = "" // some servers repeat what they were sent
	}
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		failure.Gone = true
	case resp.StatusCode == http.StatusRequestTimeout,
		resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode >= 500:
		failure.Temporary = true
		failure.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return failure
}

// describe turns a failed request into words. The HTTP client's own error
// quotes the address in full, so only its cause is used, and even that is
// replaced if a secret turns up in it.
func describe(err error, secrets []string) string {
	var wrapped *url.Error
	if errors.As(err, &wrapped) {
		err = wrapped.Err
	}
	if text := err.Error(); !mentions(text, secrets) {
		return text
	}
	return "the request failed"
}

// addressSecrets returns the parts of an address that must not be repeated:
// its path, its query, and every piece of either. A push address keeps its
// secret in a long random path segment or query value, and a server may
// well repeat that piece alone.
func addressSecrets(address *url.URL) []string {
	secrets := []string{address.Path, address.EscapedPath(), address.RawQuery}
	secrets = append(secrets, strings.Split(address.Path, "/")...)
	for _, values := range address.Query() {
		secrets = append(secrets, values...)
	}
	return secrets
}

// mentions reports whether text contains one of the secrets.
func mentions(text string, secrets []string) bool {
	for _, secret := range secrets {
		// Short pieces such as "/" or "v2" are not secrets, and looking for
		// them would hide ordinary error messages.
		if len(secret) >= 6 && strings.Contains(text, secret) {
			return true
		}
	}
	return false
}

// retryAfter reads a Retry-After header, which holds either a number of
// seconds or a date. It returns zero for anything else.
func retryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil {
		return max(time.Duration(seconds)*time.Second, 0)
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}
