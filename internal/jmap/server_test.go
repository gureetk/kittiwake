package jmap

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/store"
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

type fixture struct {
	t        *testing.T
	srv      *Server
	http     *httptest.Server
	acct     *Account
	password string
	logs     *logBuffer
}

func newFixture(t *testing.T, publicURL string, configure ...func(*Server)) *fixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "index.db"), store.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	idx, err := st.Account(context.Background(), "personal")
	if err != nil {
		t.Fatal(err)
	}
	password, err := idx.AddDevice(context.Background(), "phone")
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	acct := &Account{Name: "personal", Username: username, Index: idx,
		Capabilities: map[string]any{CapMail: map[string]any{"maxMailboxesPerEmail": 1}}}
	srv, err := New(Options{
		PublicURL: publicURL,
		Accounts:  []*Account{acct},
		Logger:    slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Register("Test/fail", CapMail, func(context.Context, *Call) (any, error) {
		return nil, errors.New("the database is on fire at /var/secret")
	})
	srv.Register("Test/refuse", CapMail, func(context.Context, *Call) (any, error) {
		return nil, &MethodError{Type: "forbidden", Description: "no"}
	})
	srv.Register("Test/panic", CapMail, func(context.Context, *Call) (any, error) {
		panic("oops")
	})
	srv.Register("Test/list", CapMail, func(_ context.Context, call *Call) (any, error) {
		var args struct {
			AccountID string `json:"accountId"`
		}
		if err := call.Decode(&args); err != nil {
			return nil, err
		}
		if _, err := call.Account(args.AccountID); err != nil {
			return nil, err
		}
		return map[string]any{"ids": []string{"a", "b"}, "list": []any{
			map[string]any{"id": "x", "threadIds": []string{"t1", "t2"}},
			map[string]any{"id": "y", "threadIds": []string{"t3"}},
		}}, nil
	})
	for _, c := range configure {
		c(srv)
	}
	h := httptest.NewServer(srv.Handler())
	t.Cleanup(h.Close)
	return &fixture{t: t, srv: srv, http: h, acct: acct, password: password, logs: logs}
}

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// do sends a request and returns the status and the decoded body.
func (f *fixture) do(method, path, auth, body string) (int, http.Header, map[string]any) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.http.URL+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	var out map[string]any
	json.Unmarshal(data, &out)
	return res.StatusCode, res.Header, out
}

func (f *fixture) api(body string) (int, map[string]any) {
	f.t.Helper()
	status, _, out := f.do("POST", "/jmap/api", basic(username, f.password), body)
	return status, out
}

// responses returns the methodResponses of an answer.
func responses(t *testing.T, out map[string]any) [][]any {
	t.Helper()
	list, ok := out["methodResponses"].([]any)
	if !ok {
		t.Fatalf("no methodResponses in %v", out)
	}
	var calls [][]any
	for _, r := range list {
		calls = append(calls, r.([]any))
	}
	return calls
}

func TestNew(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "index.db"), store.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	idx, _ := st.Account(context.Background(), "x")
	accts := []*Account{{Username: username, Index: idx}}
	for _, bad := range []string{"http://mail.example.org", "mail.example.org", "https://", "https://u:p@mail.example.org", "https://mail.example.org/?x=1"} {
		if _, err := New(Options{PublicURL: bad, Accounts: accts}); err == nil {
			t.Errorf("public address %q was accepted", bad)
		}
	}
	if _, err := New(Options{PublicURL: "https://mail.example.org"}); err == nil {
		t.Error("a server without accounts was made")
	}
}

func TestSignIn(t *testing.T) {
	f := newFixture(t, "https://mail.example.org")
	tests := []struct {
		name string
		auth string
		want int
	}{
		{"none", "", http.StatusUnauthorized},
		{"basic", basic(username, f.password), http.StatusOK},
		{"basic, other case", basic("User@Example.org", strings.ToUpper(f.password)), http.StatusOK},
		{"bearer", "Bearer " + f.password, http.StatusOK},
		{"wrong password", basic(username, "nope"), http.StatusUnauthorized},
		{"wrong user", basic("other@example.org", f.password), http.StatusUnauthorized},
		{"garbled", "Basic !!!", http.StatusUnauthorized},
		{"other scheme", "Digest x", http.StatusUnauthorized},
	}
	for _, tt := range tests {
		status, header, _ := f.do("GET", "/.well-known/jmap", tt.auth, "")
		if status != tt.want {
			t.Errorf("%s: status %d, want %d", tt.name, status, tt.want)
		}
		if status == http.StatusUnauthorized && !strings.HasPrefix(header.Get("WWW-Authenticate"), "Basic ") {
			t.Errorf("%s: no Basic challenge", tt.name)
		}
		if header.Get("Cache-Control") == "" {
			t.Errorf("%s: the answer may be cached", tt.name)
		}
	}
	if strings.Contains(f.logs.String(), f.password) {
		t.Errorf("the password is in the log:\n%s", f.logs)
	}
}

// Failed sign-ins are limited, and the limit never keeps out a device with
// the right password.
func TestFailedSignInsAreLimited(t *testing.T) {
	f := newFixture(t, "https://mail.example.org")
	var statuses []int
	for range failureBurst + 5 {
		status, _, _ := f.do("GET", "/.well-known/jmap", basic(username, "wrong"), "")
		statuses = append(statuses, status)
	}
	if statuses[0] != http.StatusUnauthorized || statuses[len(statuses)-1] != http.StatusTooManyRequests {
		t.Fatalf("statuses %v", statuses)
	}
	if n := strings.Count(f.logs.String(), "a sign-in was refused"); n != failureBurst {
		t.Errorf("%d refusals logged, want %d", n, failureBurst)
	}
	if status, _, _ := f.do("GET", "/.well-known/jmap", basic(username, f.password), ""); status != http.StatusOK {
		t.Fatalf("the right password was kept out: %d", status)
	}
}

func TestSession(t *testing.T) {
	f := newFixture(t, "https://mail.example.org/kittiwake/")
	status, _, s := f.do("GET", "/kittiwake/.well-known/jmap", basic(username, f.password), "")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if status, _, _ := f.do("GET", "/.well-known/jmap", basic(username, f.password), ""); status != http.StatusOK {
		t.Fatalf("the well-known address at the root: %d", status)
	}
	if status, _, _ := f.do("GET", "/kittiwake/jmap/session", basic(username, f.password), ""); status != http.StatusOK {
		t.Fatalf("the session address: %d", status)
	}

	id := f.acct.ID()
	want := map[string]string{
		"username":       username,
		"apiUrl":         "https://mail.example.org/kittiwake/jmap/api",
		"downloadUrl":    "https://mail.example.org/kittiwake/jmap/download/{accountId}/{blobId}/{name}?type={type}",
		"uploadUrl":      "https://mail.example.org/kittiwake/jmap/upload/{accountId}/",
		"eventSourceUrl": "https://mail.example.org/kittiwake/jmap/eventsource?types={types}&closeafter={closeafter}&ping={ping}",
	}
	for k, v := range want {
		if s[k] != v {
			t.Errorf("%s = %v, want %s", k, s[k], v)
		}
	}
	caps := s["capabilities"].(map[string]any)
	core := caps[CapCore].(map[string]any)
	if core["maxCallsInRequest"] != float64(DefaultLimits.MaxCallsInRequest) || core["maxSizeRequest"] != float64(DefaultLimits.MaxSizeRequest) {
		t.Errorf("core capability %v", core)
	}
	if _, ok := caps[CapMail]; !ok {
		t.Error("the mail capability, which has methods, is not announced")
	}
	accounts := s["accounts"].(map[string]any)
	acct := accounts[id].(map[string]any)
	if acct["name"] != username || acct["isPersonal"] != true || acct["isReadOnly"] != false {
		t.Errorf("account %v", acct)
	}
	if acct["accountCapabilities"].(map[string]any)[CapMail].(map[string]any)["maxMailboxesPerEmail"] != float64(1) {
		t.Errorf("account capabilities %v", acct["accountCapabilities"])
	}
	if s["primaryAccounts"].(map[string]any)[CapMail] != id {
		t.Errorf("primary accounts %v", s["primaryAccounts"])
	}
	state, _ := s["state"].(string)
	if state == "" {
		t.Fatal("no session state")
	}
	_, _, again := f.do("GET", "/kittiwake/jmap/session", basic(username, f.password), "")
	if again["state"] != state {
		t.Error("the session state changed by itself")
	}
	f.srv.SetCapability("urn:example:new", map[string]any{})
	_, _, changed := f.do("GET", "/kittiwake/jmap/session", basic(username, f.password), "")
	if changed["state"] == state {
		t.Error("the session state did not change with the session")
	}
}

func TestRequests(t *testing.T) {
	f := newFixture(t, "https://mail.example.org")
	id := f.acct.ID()
	call := func(calls string) string {
		return `{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],"methodCalls":` + calls + `}`
	}

	// Core/echo gives back what it was given, and the answer carries the
	// session state.
	status, out := f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Core/echo",{"hello":true,"n":[1,2]},"c1"]],"createdIds":{"k":"v"}}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %v", status, out)
	}
	r := responses(t, out)
	if len(r) != 1 || r[0][0] != "Core/echo" || r[0][2] != "c1" || r[0][1].(map[string]any)["hello"] != true {
		t.Fatalf("responses %v", r)
	}
	if out["sessionState"] == "" || out["createdIds"].(map[string]any)["k"] != "v" {
		t.Errorf("answer %v", out)
	}

	// Back-references, with "*" over arrays.
	_, out = f.api(call(`[
		["Test/list",{"accountId":"` + id + `"},"a"],
		["Core/echo",{"#ids":{"resultOf":"a","name":"Test/list","path":"/ids"},
		              "#threads":{"resultOf":"a","name":"Test/list","path":"/list/*/threadIds"},
		              "#first":{"resultOf":"a","name":"Test/list","path":"/list/0/id"}},"b"]
	]`))
	r = responses(t, out)
	echo := r[1][1].(map[string]any)
	if got, _ := json.Marshal(echo); string(got) != `{"first":"x","ids":["a","b"],"threads":["t1","t2","t3"]}` {
		t.Errorf("resolved references: %s", got)
	}

	errorType := func(r []any) string {
		if r[0] != "error" {
			return ""
		}
		return r[1].(map[string]any)["type"].(string)
	}
	tests := []struct {
		name, calls, want string
	}{
		{"unknown method", `[["Nothing/get",{},"c"]]`, "unknownMethod"},
		{"reference to nothing", `[["Core/echo",{"#x":{"resultOf":"nope","name":"Test/list","path":"/ids"}},"c"]]`, "invalidResultReference"},
		{"reference with the wrong name", `[["Test/list",{"accountId":"` + id + `"},"a"],["Core/echo",{"#x":{"resultOf":"a","name":"Mailbox/get","path":"/ids"}},"c"]]`, "invalidResultReference"},
		{"reference to a path that is not there", `[["Test/list",{"accountId":"` + id + `"},"a"],["Core/echo",{"#x":{"resultOf":"a","name":"Test/list","path":"/nope"}},"c"]]`, "invalidResultReference"},
		{"reference to an error", `[["Test/refuse",{},"a"],["Core/echo",{"#x":{"resultOf":"a","name":"Test/refuse","path":"/ids"}},"c"]]`, "invalidResultReference"},
		{"an argument given twice", `[["Test/list",{"accountId":"` + id + `"},"a"],["Core/echo",{"x":1,"#x":{"resultOf":"a","name":"Test/list","path":"/ids"}},"c"]]`, "invalidArguments"},
		{"unknown account", `[["Test/list",{"accountId":"nope"},"c"]]`, "accountNotFound"},
		{"argument of the wrong type", `[["Test/list",{"accountId":5},"c"]]`, "invalidArguments"},
		{"a refusal", `[["Test/refuse",{},"c"]]`, "forbidden"},
		{"a failure", `[["Test/fail",{},"c"]]`, "serverFail"},
		{"a panic", `[["Test/panic",{},"c"]]`, "serverFail"},
	}
	for _, tt := range tests {
		status, out := f.api(call(tt.calls))
		if status != http.StatusOK {
			t.Errorf("%s: status %d", tt.name, status)
			continue
		}
		r := responses(t, out)
		last := r[len(r)-1]
		if got := errorType(last); got != tt.want || last[2] != "c" {
			t.Errorf("%s: %v, want an error of type %s", tt.name, last, tt.want)
		}
	}

	// A method of a capability the request does not use is unknown.
	_, out = f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Test/list",{"accountId":"` + id + `"},"c"]]}`)
	if got := errorType(responses(t, out)[0]); got != "unknownMethod" {
		t.Errorf("a method outside the capabilities used: %s", got)
	}

	// A failure's cause goes to the log, not to the client.
	_, out = f.api(call(`[["Test/fail",{},"c"]]`))
	if b, _ := json.Marshal(out); strings.Contains(string(b), "fire") || strings.Contains(string(b), "secret") {
		t.Errorf("the cause reached the client: %s", b)
	}
	if !strings.Contains(f.logs.String(), "fire") {
		t.Error("the cause of a failure is not in the log")
	}
	// The log names methods, never arguments.
	f.api(call(`[["Core/echo",{"secretArgument":"hunter2"},"c"]]`))
	if strings.Contains(f.logs.String(), "hunter2") {
		t.Errorf("an argument is in the log:\n%s", f.logs)
	}
}

func TestRequestErrors(t *testing.T) {
	f := newFixture(t, "https://mail.example.org")
	big := `{"using":[],"methodCalls":[["Core/echo",{"x":"` + strings.Repeat("a", int(DefaultLimits.MaxSizeRequest)) + `"},"c"]]}`
	many := `{"using":["urn:ietf:params:jmap:core"],"methodCalls":[` + strings.Repeat(`["Core/echo",{},"c"],`, DefaultLimits.MaxCallsInRequest) + `["Core/echo",{},"c"]]}`
	tests := []struct {
		name, body, want, limit string
	}{
		{"not JSON", `{"using":`, "notJSON", ""},
		{"not an object", `[1,2]`, "notRequest", ""},
		{"no using", `{"methodCalls":[]}`, "notRequest", ""},
		{"no calls", `{"using":[]}`, "notRequest", ""},
		{"using is not a list", `{"using":"x","methodCalls":[]}`, "notRequest", ""},
		{"a call that is not a triple", `{"using":[],"methodCalls":[["Core/echo",{}]]}`, "notRequest", ""},
		{"arguments that are not an object", `{"using":[],"methodCalls":[["Core/echo",[],"c"]]}`, "notRequest", ""},
		{"unknown capability", `{"using":["urn:example:nope"],"methodCalls":[]}`, "unknownCapability", ""},
		{"too many calls", many, "limit", "maxCallsInRequest"},
		{"too large", big, "limit", "maxSizeRequest"},
	}
	for _, tt := range tests {
		status, out := f.api(tt.body)
		if status != http.StatusBadRequest || out["type"] != "urn:ietf:params:jmap:error:"+tt.want || out["status"] != float64(400) {
			t.Errorf("%s: %d %v, want 400 %s", tt.name, status, out, tt.want)
		}
		if tt.limit != "" && out["limit"] != tt.limit {
			t.Errorf("%s: limit %v, want %s", tt.name, out["limit"], tt.limit)
		}
	}
	if status, out := f.api(`{"using":[],"methodCalls":[]}`); status != http.StatusOK || len(responses(t, out)) != 0 {
		t.Errorf("an empty request: %d %v", status, out)
	}
}

// Requests beyond the limit wait for others to finish.
func TestConcurrentRequests(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.requests = make(chan struct{}, 1)
		s.Register("Test/block", CapMail, func(context.Context, *Call) (any, error) {
			started <- struct{}{}
			<-release
			return map[string]any{}, nil
		})
	})
	body := `{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Test/block",{},"c"]]}`
	done := make(chan int, 2)
	for range 2 {
		go func() {
			status, _ := f.api(body)
			done <- status
		}()
	}
	<-started
	select {
	case <-started:
		t.Fatal("two requests ran at once with a limit of one")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for range 2 {
		if status := <-done; status != http.StatusOK {
			t.Fatalf("status %d", status)
		}
	}
}

func TestEvaluate(t *testing.T) {
	var doc any
	json.Unmarshal([]byte(`{"a":{"b/c":[1,2],"d~e":"x"},"list":[{"ids":[1,2]},{"ids":[3]},{"ids":[]}],"plain":[{"v":1},{"v":2}]}`), &doc)
	tests := []struct {
		path string
		want string
		ok   bool
	}{
		{"", `{"a":{"b/c":[1,2],"d~e":"x"},"list":[{"ids":[1,2]},{"ids":[3]},{"ids":[]}],"plain":[{"v":1},{"v":2}]}`, true},
		{"/a/b~1c/1", `2`, true},
		{"/a/d~0e", `"x"`, true},
		{"/list/*/ids", `[1,2,3]`, true},
		{"/plain/*/v", `[1,2]`, true},
		{"/list/1/ids/0", `3`, true},
		{"/list/01/ids", ``, false},
		{"/list/9", ``, false},
		{"/missing", ``, false},
		{"a", ``, false},
		{"/plain/*/missing", ``, false},
	}
	for _, tt := range tests {
		got, ok := evaluate(doc, tt.path)
		if ok != tt.ok {
			t.Errorf("%q: ok %v", tt.path, ok)
			continue
		}
		if ok {
			if b, _ := json.Marshal(got); string(b) != tt.want {
				t.Errorf("%q: %s, want %s", tt.path, b, tt.want)
			}
		}
	}
}

// Objects a call creates can be named by their creation ids in later calls
// of the same request, and the response says which ids they got.
func TestCreationIDs(t *testing.T) {
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.Register("Test/create", CapCore, func(_ context.Context, call *Call) (any, error) {
			var args struct {
				Create []string `json:"create"`
			}
			if err := call.Decode(&args); err != nil {
				return nil, err
			}
			for _, k := range args.Create {
				call.Created(k, "id-"+k)
			}
			return map[string]any{}, nil
		})
		s.Register("Test/resolve", CapCore, func(_ context.Context, call *Call) (any, error) {
			var args struct {
				IDs []string `json:"ids"`
			}
			if err := call.Decode(&args); err != nil {
				return nil, err
			}
			out := map[string]any{}
			for _, id := range args.IDs {
				if got, ok := call.ResolveID(id); ok {
					out[id] = got
				} else {
					out[id] = nil
				}
			}
			return out, nil
		})
	})
	resolve := `["Test/resolve",{"ids":["#k1","#k2","#given","#unknown","plain"]},"c2"]`
	status, out := f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[` +
		`["Test/create",{"create":["k1","k2"]},"c1"],` + resolve + `],"createdIds":{"given":"id-given"}}`)
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	got := responses(t, out)[1][1].(map[string]any)
	want := map[string]any{"#k1": "id-k1", "#k2": "id-k2", "#given": "id-given", "#unknown": nil, "plain": "plain"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s resolved to %v, want %v", k, got[k], v)
		}
	}
	ids, _ := out["createdIds"].(map[string]any)
	if len(ids) != 3 || ids["k1"] != "id-k1" || ids["given"] != "id-given" {
		t.Errorf("createdIds %v", out["createdIds"])
	}

	// Without createdIds in the request there is none in the response, but
	// creation ids still work within the request.
	_, out = f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[` +
		`["Test/create",{"create":["k1"]},"c1"],` + resolve + `]}`)
	if _, ok := out["createdIds"]; ok {
		t.Errorf("createdIds in the response though the request had none: %v", out["createdIds"])
	}
	if got := responses(t, out)[1][1].(map[string]any); got["#k1"] != "id-k1" {
		t.Errorf("#k1 resolved to %v", got["#k1"])
	}

	// A creation id does not carry over to the next request.
	_, out = f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[` + resolve + `]}`)
	if got := responses(t, out)[0][1].(map[string]any); got["#k1"] != nil {
		t.Errorf("#k1 from an earlier request resolved to %v", got["#k1"])
	}
}

func TestImplicitCalls(t *testing.T) {
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.Register("Test/outer", CapCore, func(_ context.Context, call *Call) (any, error) {
			var args struct {
				Fail      bool `json:"fail"`
				InnerFail bool `json:"innerFail"`
			}
			if err := call.Decode(&args); err != nil {
				return nil, err
			}
			call.Created("k1", "id-k1")
			inner, err := call.Implicit("Test/inner", map[string]any{"id": "#k1"})
			if err != nil {
				return nil, err
			}
			var in struct {
				ID string `json:"id"`
			}
			if err := inner.Decode(&in); err != nil {
				return nil, err
			}
			resolved, _ := inner.ResolveID(in.ID)
			if args.InnerFail {
				call.Follow("Test/inner", nil, &MethodError{Type: "invalidArguments"})
			} else {
				call.Follow("Test/inner", map[string]any{"resolved": resolved}, nil)
			}
			if args.Fail {
				return nil, &MethodError{Type: "forbidden"}
			}
			return map[string]any{"outer": true}, nil
		})
	})
	_, out := f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Test/outer",{},"c1"],["Core/echo",{"a":1},"c2"]]}`)
	r := responses(t, out)
	if len(r) != 3 || r[0][0] != "Test/outer" || r[1][0] != "Test/inner" || r[1][2] != "c1" || r[2][0] != "Core/echo" {
		t.Fatalf("responses %v", r)
	}
	if r[1][1].(map[string]any)["resolved"] != "id-k1" {
		t.Errorf("the implicit call did not share creation ids: %v", r[1][1])
	}

	_, out = f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Test/outer",{"innerFail":true},"c1"]]}`)
	r = responses(t, out)
	if len(r) != 2 || r[1][0] != "error" || r[1][2] != "c1" || r[1][1].(map[string]any)["type"] != "invalidArguments" {
		t.Errorf("a failed implicit call: %v", r)
	}

	// A call that fails says so alone.
	_, out = f.api(`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Test/outer",{"fail":true},"c1"]]}`)
	r = responses(t, out)
	if len(r) != 1 || r[0][0] != "error" {
		t.Errorf("a failed call with an implicit one: %v", r)
	}
}
