package jmappush

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/push"
	"github.com/gureetk/kittiwake/internal/pushtest"
	"github.com/gureetk/kittiwake/internal/store"
	"github.com/gureetk/kittiwake/internal/webpush"
)

const username = "user@example.org"

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fixture is a JMAP server with a pusher, two devices and a push server.
type fixture struct {
	t         *testing.T
	st        *store.Store
	idx       *store.Account
	acct      *jmap.Account
	srv       *jmap.Server
	http      *httptest.Server
	endpoint  *pushtest.Endpoint
	pusher    *Pusher
	passwords map[string]string
	logs      *logBuffer
	uid       uint32
	stop      func()
}

type options struct {
	plaintext bool
	merge     time.Duration
	path      string // an index to reuse
	key       store.Key
	endpoint  *pushtest.Endpoint // a push server to reuse
	noStart   bool               // leave the pusher to the test to start
}

func newFixture(t *testing.T, opts options) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, passwords: map[string]string{}, logs: &logBuffer{}}
	if opts.path == "" {
		opts.path = filepath.Join(t.TempDir(), "index.db")
		opts.key = store.NewKey()
	}
	var err error
	if f.st, err = store.Open(opts.path, opts.key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.st.Close() })
	if f.idx, err = f.st.Account(ctx, "personal"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"phone", "tablet"} {
		if pw, err := f.idx.AddDevice(ctx, name); err == nil {
			f.passwords[name] = pw
		}
	}
	logger := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.acct = &jmap.Account{Name: "personal", Username: username, Index: f.idx, Capabilities: map[string]any{}}
	if f.srv, err = jmap.New(jmap.Options{PublicURL: "https://mail.example.org", Accounts: []*jmap.Account{f.acct}, Logger: logger}); err != nil {
		t.Fatal(err)
	}
	f.endpoint = opts.endpoint
	if f.endpoint == nil {
		f.endpoint = pushtest.NewEndpoint(t)
	}
	if opts.merge == 0 {
		opts.merge = 20 * time.Millisecond
	}
	sender, err := push.NewSender(push.Options{
		AllowedHosts: []string{f.endpoint.Host()},
		Waits:        []time.Duration{10 * time.Millisecond},
		TLSConfig:    f.endpoint.TLSConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.pusher, err = New(Options{Server: f.srv, Accounts: []*jmap.Account{f.acct}, Sender: sender,
		AllowPlaintext: opts.plaintext, Logger: logger, Merge: opts.merge})
	if err != nil {
		t.Fatal(err)
	}
	f.http = httptest.NewServer(f.srv.Handler())
	t.Cleanup(f.http.Close)
	if !opts.noStart {
		f.start()
	}
	return f
}

// start runs the pusher until the test ends or stop is called.
func (f *fixture) start() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.pusher.Run(ctx)
		close(done)
	}()
	var once sync.Once
	f.stop = func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	f.t.Cleanup(f.stop)
}

// call makes one method call as a device and returns the response's name
// and arguments.
func (f *fixture) call(device, name string, args any) (string, map[string]any) {
	f.t.Helper()
	out := f.request(device, []any{[]any{name, args, "c1"}}, nil)
	resp := out["methodResponses"].([]any)[0].([]any)
	return resp[0].(string), resp[1].(map[string]any)
}

func (f *fixture) request(device string, calls []any, createdIDs map[string]string) map[string]any {
	f.t.Helper()
	req := map[string]any{"using": []string{jmap.CapCore}, "methodCalls": calls}
	if createdIDs != nil {
		req["createdIds"] = createdIDs
	}
	body, _ := json.Marshal(req)
	r, err := http.NewRequest("POST", f.http.URL+"/jmap/api", bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+f.passwords[device])))
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil || res.StatusCode != http.StatusOK {
		f.t.Fatalf("status %d: %s", res.StatusCode, data)
	}
	return out
}

// client is a device's side of push: its keys, as a phone makes them.
type client struct {
	private *ecdh.PrivateKey
	auth    []byte
}

func newClient(t *testing.T) *client {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	return &client{private: priv, auth: auth}
}

func (c *client) keys() map[string]any {
	return map[string]any{
		"p256dh": base64.RawURLEncoding.EncodeToString(c.private.PublicKey().Bytes()),
		"auth":   base64.RawURLEncoding.EncodeToString(c.auth),
	}
}

// read decrypts a push message, or takes it as it is if it is plain.
func (c *client) read(t *testing.T, r pushtest.Request) map[string]any {
	t.Helper()
	body := []byte(r.Body)
	if c != nil {
		if r.Header.Get("Content-Encoding") != "aes128gcm" {
			t.Fatalf("an encrypted message has Content-Encoding %q", r.Header.Get("Content-Encoding"))
		}
		var err error
		if body, err = webpush.Decrypt(c.private, c.auth, body); err != nil {
			t.Fatal(err)
		}
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("a push message is not JSON: %q", body)
	}
	return out
}

// waitRequests waits until the push server has received n requests.
func (f *fixture) waitRequests(n int) []pushtest.Request {
	f.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := f.endpoint.Requests()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("the push server received %d messages, want %d; the log:\n%s", len(got), n, f.logs)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// quiet checks that the push server receives no more than n requests in a
// while.
func (f *fixture) quiet(n int) {
	f.t.Helper()
	time.Sleep(200 * time.Millisecond)
	if got := f.endpoint.Requests(); len(got) > n {
		f.t.Fatalf("the push server received %d messages, want %d", len(got), n)
	}
}

// subscribe makes a subscription for a device and returns its id.
func (f *fixture) subscribe(device string, c *client, extra map[string]any) string {
	f.t.Helper()
	sub := map[string]any{"deviceClientId": "client-" + device, "url": f.endpoint.Address("/up/" + device + "-secret-path?up=1")}
	if c != nil {
		sub["keys"] = c.keys()
	}
	for k, v := range extra {
		sub[k] = v
	}
	name, out := f.call(device, "PushSubscription/set", map[string]any{"create": map[string]any{"k1": sub}})
	created, _ := out["created"].(map[string]any)
	if name != "PushSubscription/set" || created["k1"] == nil {
		f.t.Fatalf("not created: %s %v", name, out)
	}
	return created["k1"].(map[string]any)["id"].(string)
}

// verify finds the verification message for a subscription and sends its
// code back.
func (f *fixture) verify(device string, c *client, id string) {
	f.t.Helper()
	var code any
	deadline := time.Now().Add(15 * time.Second)
	for code == nil {
		for _, r := range f.endpoint.Requests() {
			plain, err := webpush.Decrypt(c.private, c.auth, []byte(r.Body))
			var msg map[string]any
			if err == nil && json.Unmarshal(plain, &msg) == nil &&
				msg["@type"] == "PushVerification" && msg["pushSubscriptionId"] == id {
				code = msg["verificationCode"]
			}
		}
		if time.Now().After(deadline) {
			f.t.Fatal("no verification message arrived")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_, out := f.call(device, "PushSubscription/set", map[string]any{"update": map[string]any{
		id: map[string]any{"verificationCode": code}}})
	if updated, _ := out["updated"].(map[string]any); updated == nil {
		f.t.Fatalf("verification refused: %v", out)
	}
}

// deliver puts a new message in the inbox of the index.
func (f *fixture) deliver() {
	f.t.Helper()
	f.uid++
	id := fmt.Sprintf("<m%d@example.org>", f.uid)
	err := f.idx.Apply(context.Background(), &store.Batch{
		Folders: []store.FolderInfo{{Name: "INBOX", Role: "inbox", Delimiter: "/", Selectable: true, Subscribed: true}},
		Syncs: []store.FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: f.uid, Added: []store.NewEmail{{
			UID: f.uid, Received: time.Unix(1_700_000_000, 0), Size: 100, MessageID: id,
			Header: []byte("Message-ID: " + id + "\r\nSubject: hello\r\n"),
		}}}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// read marks a message as seen in the index.
func (f *fixture) markSeen(uid uint32) {
	f.t.Helper()
	err := f.idx.Apply(context.Background(), &store.Batch{Syncs: []store.FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: f.uid,
		Changed: []store.FlagChange{{UID: uid, Flags: store.FlagSeen}}}}})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) states() store.States {
	f.t.Helper()
	s, err := f.idx.States(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// The flow a mail app follows: subscribe with keys, read the code from the
// verification message, send it back, then hear of every change.
func TestSubscribeVerifyAndPush(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	f.deliver()
	id := f.subscribe("phone", c, map[string]any{"types": []string{"Email"}})

	got := f.waitRequests(1)
	r := got[0]
	if r.Method != "POST" || r.Path != "/up/phone-secret-path" || r.Query != "up=1" {
		t.Errorf("verification posted as %s %s?%s", r.Method, r.Path, r.Query)
	}
	if r.Header.Get("TTL") == "" {
		t.Error("no TTL header")
	}
	if strings.Contains(r.Body, "PushVerification") {
		t.Error("the verification went out in the clear")
	}

	// Nothing but the verification until the client sends the code back.
	f.deliver()
	f.quiet(1)
	f.deliver()
	f.quiet(1)

	f.verify("phone", c, id)
	f.deliver()
	msg := c.read(t, f.waitRequests(2)[1])
	want := map[string]any{"@type": "StateChange", "changed": map[string]any{f.acct.ID(): map[string]any{"Email": f.states().Email}}}
	if !equalJSON(msg, want) {
		t.Errorf("state change %v, want %v", msg, want)
	}

	// A change of flags is a change to Email too.
	f.markSeen(1)
	msg = c.read(t, f.waitRequests(3)[2])
	if !equalJSON(msg["changed"], map[string]any{f.acct.ID(): map[string]any{"Email": f.states().Email}}) {
		t.Errorf("state change after a flag change: %v", msg)
	}
	f.quiet(3)
}

// A subscription for every type hears of each one that moved, and of
// nothing that did not.
func TestAllTypes(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	f.deliver()
	id := f.subscribe("phone", c, nil)
	f.verify("phone", c, id)

	f.deliver()
	s := f.states()
	msg := c.read(t, f.waitRequests(2)[1])
	want := map[string]any{f.acct.ID(): map[string]any{"Email": s.Email, "Mailbox": s.Mailbox, "Thread": s.Thread, "EmailDelivery": s.EmailDelivery}}
	if !equalJSON(msg["changed"], want) {
		t.Errorf("after new mail: %v, want %v", msg["changed"], want)
	}

	// Reading a message moves Email and Mailbox (whose counts changed),
	// not Thread or EmailDelivery.
	f.markSeen(1)
	s = f.states()
	msg = c.read(t, f.waitRequests(3)[2])
	want = map[string]any{f.acct.ID(): map[string]any{"Email": s.Email, "Mailbox": s.Mailbox}}
	if !equalJSON(msg["changed"], want) {
		t.Errorf("after a flag change: %v, want %v", msg["changed"], want)
	}

	// Changing the types starts from the states as they are then.
	_, out := f.call("phone", "PushSubscription/set", map[string]any{"update": map[string]any{id: map[string]any{"types": []string{"EmailDelivery"}}}})
	if out["updated"] == nil {
		t.Fatalf("update refused: %v", out)
	}
	f.markSeen(2)
	f.quiet(3)
	f.deliver()
	msg = c.read(t, f.waitRequests(4)[3])
	if !equalJSON(msg["changed"], map[string]any{f.acct.ID(): map[string]any{"EmailDelivery": f.states().EmailDelivery}}) {
		t.Errorf("after changing types: %v", msg["changed"])
	}
}

func TestChangesAreMerged(t *testing.T) {
	f := newFixture(t, options{merge: time.Second})
	c := newClient(t)
	id := f.subscribe("phone", c, nil)
	f.verify("phone", c, id)
	for range 3 {
		f.deliver()
	}
	f.waitRequests(2)
	f.quiet(2)
	got := f.endpoint.Requests()
	last := c.read(t, got[len(got)-1])
	if !equalJSON(last["changed"].(map[string]any)[f.acct.ID()].(map[string]any)["Email"], f.states().Email) {
		t.Errorf("the last message does not carry the latest state: %v", last)
	}
}

// A subscription gets one message at a time, in order: a change made
// while one is on its way waits for it.
func TestOneMessageAtATime(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	id := f.subscribe("phone", c, nil)
	f.verify("phone", c, id)
	const slow = 300 * time.Millisecond
	f.endpoint.Reply(func(_ int, w http.ResponseWriter) {
		time.Sleep(slow)
		w.WriteHeader(http.StatusCreated)
	})
	f.deliver()
	f.waitRequests(2)
	f.deliver()
	got := f.waitRequests(3)
	if gap := got[2].At.Sub(got[1].At); gap < slow*3/4 {
		t.Errorf("the second message arrived %v after the first, while the first was still being answered", gap)
	}
	if msg := c.read(t, got[2]); !equalJSON(msg["changed"].(map[string]any)[f.acct.ID()].(map[string]any)["Email"], f.states().Email) {
		t.Errorf("the second message does not carry the latest state: %v", msg)
	}
	f.quiet(3)
}

// Verifications go out a few at a time, however many subscriptions are
// made at once: one to a push server that is slow to answer holds up the
// others rather than adding to what is under way.
func TestVerificationsGoOutAFewAtATime(t *testing.T) {
	f := newFixture(t, options{})
	release := make(chan struct{})
	f.endpoint.Reply(func(_ int, w http.ResponseWriter) {
		<-release
		w.WriteHeader(http.StatusCreated)
	})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free)
	c := newClient(t)
	const made = 3 * verifiers
	for range made / 2 {
		f.subscribe("phone", c, nil)
		f.subscribe("tablet", c, nil)
	}
	f.waitRequests(verifiers)
	f.quiet(verifiers)
	free()
	f.waitRequests(made)
}

func TestPlaintext(t *testing.T) {
	refused := newFixture(t, options{})
	_, out := refused.call("phone", "PushSubscription/set", map[string]any{"create": map[string]any{
		"k1": map[string]any{"deviceClientId": "c", "url": refused.endpoint.Address("/up")}}})
	if !hasSetError(out, "notCreated", "k1", "invalidProperties", "keys") {
		t.Errorf("a subscription without keys: %v", out)
	}

	f := newFixture(t, options{plaintext: true})
	id := f.subscribe("phone", nil, nil)
	r := f.waitRequests(1)[0]
	if r.Header.Get("Content-Encoding") != "" || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		t.Errorf("plain message headers %v", r.Header)
	}
	var plain *client
	msg := plain.read(t, r)
	if msg["@type"] != "PushVerification" || msg["pushSubscriptionId"] != id {
		t.Errorf("plain verification %v", msg)
	}
}

func TestGet(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	expires := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	id := f.subscribe("phone", c, map[string]any{"types": []string{"Email"}, "expires": expires.Format(utcDate)})
	other := f.subscribe("tablet", newClient(t), nil)

	_, out := f.call("phone", "PushSubscription/get", map[string]any{})
	list := out["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("the phone sees %v", list)
	}
	want := map[string]any{"id": id, "deviceClientId": "client-phone", "verificationCode": nil,
		"expires": expires.Format(utcDate), "types": []any{"Email"}}
	if !equalJSON(list[0], want) {
		t.Errorf("got %v, want %v", list[0], want)
	}
	if _, ok := out["state"]; ok {
		t.Error("PushSubscription/get returned a state")
	}

	f.verify("phone", c, id)
	_, out = f.call("phone", "PushSubscription/get", map[string]any{"ids": []string{id, other, "nonsense"}, "properties": []string{"verificationCode"}})
	list = out["list"].([]any)
	if len(list) != 1 || len(list[0].(map[string]any)) != 2 || list[0].(map[string]any)["verificationCode"] == nil {
		t.Errorf("after verifying: %v", list)
	}
	if !equalJSON(out["notFound"], []any{other, "nonsense"}) {
		t.Errorf("notFound %v: another device's subscription must not be found", out["notFound"])
	}

	for _, prop := range []string{"url", "keys"} {
		name, out := f.call("phone", "PushSubscription/get", map[string]any{"properties": []string{"id", prop}})
		if name != "error" || out["type"] != "forbidden" {
			t.Errorf("asking for %s: %s %v", prop, name, out)
		}
	}
	if name, out := f.call("phone", "PushSubscription/get", map[string]any{"properties": []string{"colour"}}); name != "error" || out["type"] != "invalidArguments" {
		t.Errorf("asking for an unknown property: %s %v", name, out)
	}
	_, out = f.call("tablet", "PushSubscription/get", map[string]any{"ids": nil})
	if list := out["list"].([]any); len(list) != 1 || list[0].(map[string]any)["id"] != other {
		t.Errorf("the tablet sees %v", list)
	}
}

func TestCreateRefuses(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	good := func() map[string]any {
		return map[string]any{"deviceClientId": "c", "url": f.endpoint.Address("/up"), "keys": c.keys()}
	}
	with := func(k string, v any) map[string]any {
		s := good()
		if v == nil {
			delete(s, k)
		} else {
			s[k] = v
		}
		return s
	}
	cases := []struct {
		name     string
		sub      map[string]any
		property string
	}{
		{"no url", with("url", nil), "url"},
		{"plain http", with("url", strings.Replace(f.endpoint.Address("/up"), "https:", "http:", 1)), "url"},
		{"another host", with("url", "https://push.example.org/up"), "url"},
		{"no client id", with("deviceClientId", nil), "deviceClientId"},
		{"keys not an object", with("keys", "key"), "keys"},
		{"short secret", with("keys", map[string]any{"p256dh": c.keys()["p256dh"], "auth": "AAAA"}), "keys"},
		{"not a key", with("keys", map[string]any{"p256dh": "BAAA", "auth": c.keys()["auth"]}), "keys"},
		{"a code from the client", with("verificationCode", "1234"), "verificationCode"},
		{"expired", with("expires", time.Now().Add(-time.Minute).UTC().Format(utcDate)), "expires"},
		{"not a date", with("expires", "tomorrow"), "expires"},
		{"types not a list", with("types", "Email"), "types"},
		{"a long url", with("url", f.endpoint.Address("/up?"+strings.Repeat("x", maxURL))), "url"},
		{"too many types", with("types", slices.Repeat([]string{"Email"}, maxTypes+1)), "types"},
		{"a long type", with("types", []string{strings.Repeat("x", maxTypeName+1)}), "types"},
		{"an id", with("id", "p1"), "id"},
		{"an unknown property", with("colour", "blue"), "colour"},
	}
	for _, tc := range cases {
		_, out := f.call("phone", "PushSubscription/set", map[string]any{"create": map[string]any{"k1": tc.sub}})
		if !hasSetError(out, "notCreated", "k1", "invalidProperties", tc.property) {
			t.Errorf("%s: %v", tc.name, out)
		}
	}
	// None of them was kept, and none was sent anything.
	if subs, _ := f.idx.Subscriptions(context.Background(), ""); len(subs) != 0 {
		t.Errorf("kept %d", len(subs))
	}
	f.quiet(0)

	for range store.MaxSubscriptions {
		f.subscribe("phone", c, nil)
	}
	_, out := f.call("phone", "PushSubscription/set", map[string]any{"create": map[string]any{"k1": good()}})
	if !hasSetError(out, "notCreated", "k1", "overQuota", "") {
		t.Errorf("one too many: %v", out)
	}
}

func TestUpdate(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	id := f.subscribe("phone", c, nil)
	f.waitRequests(1)
	update := func(device string, patch map[string]any) map[string]any {
		_, out := f.call(device, "PushSubscription/set", map[string]any{"update": map[string]any{id: patch}})
		return out
	}
	if out := update("phone", map[string]any{"verificationCode": "wrong"}); !hasSetError(out, "notUpdated", id, "invalidProperties", "verificationCode") {
		t.Errorf("a wrong code: %v", out)
	}
	for _, prop := range []string{"url", "keys", "deviceClientId", "id"} {
		if out := update("phone", map[string]any{prop: "x"}); !hasSetError(out, "notUpdated", id, "invalidProperties", prop) {
			t.Errorf("changing %s: %v", prop, out)
		}
	}
	if out := update("phone", map[string]any{"types": slices.Repeat([]string{"Email"}, maxTypes+1)}); !hasSetError(out, "notUpdated", id, "invalidProperties", "types") {
		t.Errorf("too many types: %v", out)
	}
	if out := update("phone", map[string]any{"types/0": "Email"}); !hasSetError(out, "notUpdated", id, "invalidPatch", "") {
		t.Errorf("a patch inside a property: %v", out)
	}
	if out := update("tablet", map[string]any{"expires": nil}); !hasSetError(out, "notUpdated", id, "notFound", "") {
		t.Errorf("another device's subscription: %v", out)
	}
	if subs, _ := f.idx.Subscriptions(context.Background(), "phone"); subs[0].Verified {
		t.Error("verified by a wrong code")
	}

	// An expiry too far ahead is brought forward, and the client told.
	far := time.Now().Add(365 * 24 * time.Hour).UTC().Format(utcDate)
	out := update("phone", map[string]any{"expires": far})
	got, _ := out["updated"].(map[string]any)[id].(map[string]any)
	at, err := time.Parse(utcDate, fmt.Sprint(got["expires"]))
	if err != nil || at.After(time.Now().Add(MaxExpiry)) || at.Before(time.Now().Add(MaxExpiry-time.Hour)) {
		t.Errorf("a far expiry became %v", out["updated"])
	}
	// One within bounds is kept and not repeated back.
	near := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(utcDate)
	if out := update("phone", map[string]any{"expires": near}); !equalJSON(out["updated"], map[string]any{id: nil}) {
		t.Errorf("a near expiry: %v", out["updated"])
	}
}

// A subscription asked for without an expiry, or with one too far ahead,
// gets the longest the server allows, and the client is told.
func TestCreateExpiry(t *testing.T) {
	f := newFixture(t, options{})
	for _, expires := range []any{nil, time.Now().Add(365 * 24 * time.Hour).UTC().Format(utcDate)} {
		sub := map[string]any{"deviceClientId": "c", "url": f.endpoint.Address("/up"), "keys": newClient(t).keys()}
		if expires != nil {
			sub["expires"] = expires
		}
		_, out := f.call("phone", "PushSubscription/set", map[string]any{"create": map[string]any{"k1": sub}})
		created := out["created"].(map[string]any)["k1"].(map[string]any)
		at, err := time.Parse(utcDate, fmt.Sprint(created["expires"]))
		if created["id"] == nil || err != nil || at.After(time.Now().Add(MaxExpiry)) || at.Before(time.Now().Add(MaxExpiry-time.Hour)) {
			t.Errorf("asked for expiry %v, created %v", expires, created)
		}
	}
	// One within bounds is kept, and not repeated back.
	near := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(utcDate)
	_, out := f.call("phone", "PushSubscription/set", map[string]any{"create": map[string]any{"k1": map[string]any{
		"deviceClientId": "c", "url": f.endpoint.Address("/up"), "keys": newClient(t).keys(), "expires": near}}})
	created := out["created"].(map[string]any)["k1"].(map[string]any)
	if _, ok := created["expires"]; ok || created["id"] == nil {
		t.Errorf("asked for %s, created %v", near, created)
	}
	_, out = f.call("phone", "PushSubscription/get", map[string]any{"ids": []string{created["id"].(string)}, "properties": []string{"expires"}})
	if got := out["list"].([]any)[0].(map[string]any)["expires"]; got != near {
		t.Errorf("kept %v, asked for %s", got, near)
	}
}

// Creation ids work across the calls of a request.
func TestDestroy(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	kept := f.subscribe("phone", c, nil)
	sub := map[string]any{"deviceClientId": "c", "url": f.endpoint.Address("/up"), "keys": c.keys()}
	out := f.request("phone", []any{
		[]any{"PushSubscription/set", map[string]any{"create": map[string]any{"new": sub}}, "c1"},
		[]any{"PushSubscription/set", map[string]any{"destroy": []string{"#new", "#unknown", kept}}, "c2"},
	}, map[string]string{})
	responses := out["methodResponses"].([]any)
	newID := responses[0].([]any)[1].(map[string]any)["created"].(map[string]any)["new"].(map[string]any)["id"]
	second := responses[1].([]any)[1].(map[string]any)
	if !equalJSON(second["destroyed"], []any{newID, kept}) || !hasSetError(second, "notDestroyed", "#unknown", "notFound", "") {
		t.Errorf("destroy: %v", second)
	}
	if !equalJSON(out["createdIds"], map[string]any{"new": newID}) {
		t.Errorf("createdIds %v", out["createdIds"])
	}
	if subs, _ := f.idx.Subscriptions(context.Background(), ""); len(subs) != 0 {
		t.Errorf("left: %v", subs)
	}

	// Another device's cannot be destroyed.
	other := f.subscribe("tablet", c, nil)
	_, res := f.call("phone", "PushSubscription/set", map[string]any{"destroy": []string{other}})
	if !hasSetError(res, "notDestroyed", other, "notFound", "") {
		t.Errorf("destroying another device's: %v", res)
	}
}

// An address the push server no longer knows is forgotten.
func TestGoneAddressIsRemoved(t *testing.T) {
	f := newFixture(t, options{})
	f.endpoint.Status(http.StatusGone)
	f.subscribe("phone", newClient(t), nil)
	f.waitRequests(1)
	deadline := time.Now().Add(10 * time.Second)
	for {
		subs, err := f.idx.Subscriptions(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if len(subs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the subscription was kept")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The same for one that goes later.
	f.endpoint.Status(http.StatusCreated)
	c := newClient(t)
	id := f.subscribe("phone", c, nil)
	f.verify("phone", c, id)
	f.endpoint.Status(http.StatusNotFound)
	f.deliver()
	f.waitRequests(3)
	for {
		subs, _ := f.idx.Subscriptions(context.Background(), "")
		if len(subs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the subscription was kept")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A state change that did not arrive goes out with the next one.
func TestFailedDeliveryCatchesUp(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	id := f.subscribe("phone", c, map[string]any{"types": []string{"EmailDelivery", "Thread"}})
	f.verify("phone", c, id)

	f.endpoint.Status(http.StatusInternalServerError)
	f.deliver()
	f.waitRequests(3) // the first try and the one after the wait
	f.quiet(3)        // and no more: a failure is not tried again at once

	// The next change, though it moves neither type, brings the news that
	// did not arrive.
	f.endpoint.Status(http.StatusCreated)
	f.markSeen(1)
	msg := c.read(t, f.waitRequests(4)[3])
	s := f.states()
	if !equalJSON(msg["changed"], map[string]any{f.acct.ID(): map[string]any{"EmailDelivery": s.EmailDelivery, "Thread": s.Thread}}) {
		t.Errorf("after the failure: %v", msg)
	}
}

// After a restart, verified subscriptions hear of changes made from then
// on.
func TestAfterRestart(t *testing.T) {
	path, key := filepath.Join(t.TempDir(), "index.db"), store.NewKey()
	f := newFixture(t, options{path: path, key: key})
	c := newClient(t)
	id := f.subscribe("phone", c, nil)
	f.verify("phone", c, id)
	f.stop()
	f.st.Close()

	// Mail indexed before the pusher runs, as the first sweep after a
	// start may be, is told of too.
	g := newFixture(t, options{path: path, key: key, endpoint: f.endpoint, noStart: true})
	g.passwords = f.passwords
	g.uid = f.uid
	g.deliver()
	g.start()
	msg := c.read(t, g.waitRequests(2)[1])
	if msg["@type"] != "StateChange" {
		t.Errorf("after the restart: %v", msg)
	}
}

// Nothing secret reaches the log: not the address, the keys, nor the code.
func TestLogsHoldNoSecrets(t *testing.T) {
	f := newFixture(t, options{})
	c := newClient(t)
	id := f.subscribe("phone", c, nil)
	f.verify("phone", c, id)
	code, _ := f.idx.Subscriptions(context.Background(), "phone")
	f.endpoint.Status(http.StatusInternalServerError)
	f.deliver()
	f.waitRequests(3)
	f.endpoint.Status(http.StatusGone)
	f.deliver()
	f.waitRequests(4)
	f.stop()

	logs := f.logs.String()
	if !strings.Contains(logs, id) {
		t.Fatalf("the log does not mention the subscription at all:\n%s", logs)
	}
	for _, secret := range []string{"secret-path", "up=1", c.keys()["p256dh"].(string), c.keys()["auth"].(string), code[0].Code} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log holds %q:\n%s", secret, logs)
		}
	}
}

// hasSetError reports whether a /set response has a SetError of the given
// type under key in the named map, naming property if it is not empty.
func hasSetError(out map[string]any, field, key, typ, property string) bool {
	m, _ := out[field].(map[string]any)
	e, _ := m[key].(map[string]any)
	if e == nil || e["type"] != typ {
		return false
	}
	if property == "" {
		return true
	}
	props, _ := e["properties"].([]any)
	return len(props) == 1 && props[0] == property
}

func equalJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// Changes to identities and submissions are told of to subscriptions that
// want them, and only to those.
func TestIdentityAndSubmissionChanges(t *testing.T) {
	f := newFixture(t, options{})
	all, mail := newClient(t), newClient(t)
	id := f.subscribe("phone", all, nil)
	f.verify("phone", all, id)
	onlyMail := f.subscribe("phone", mail, map[string]any{"types": []string{"Email"}})
	f.verify("phone", mail, onlyMail)
	ctx := context.Background()

	if _, err := f.idx.AddIdentity(ctx, store.Identity{Email: "alias@example.org"}); err != nil {
		t.Fatal(err)
	}
	msg := all.read(t, f.waitRequests(3)[2])
	if !equalJSON(msg["changed"], map[string]any{f.acct.ID(): map[string]any{"Identity": f.states().Identity}}) {
		t.Errorf("after a new identity: %v", msg["changed"])
	}
	if _, err := f.idx.AddSubmission(ctx, store.Submission{Identity: "i1", Email: "e1", Thread: "t1"}); err != nil {
		t.Fatal(err)
	}
	msg = all.read(t, f.waitRequests(4)[3])
	if !equalJSON(msg["changed"], map[string]any{f.acct.ID(): map[string]any{"EmailSubmission": f.states().EmailSubmission}}) {
		t.Errorf("after a submission: %v", msg["changed"])
	}
	f.quiet(4) // nothing for the subscription that wants mail only
}
