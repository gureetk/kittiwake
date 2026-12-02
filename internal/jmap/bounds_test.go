package jmap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// dial opens a connection of its own to the fixture's server, for a client
// that does not behave as net/http's does.
func (f *fixture) dial() net.Conn {
	f.t.Helper()
	conn, err := net.Dial("tcp", f.http.Listener.Addr().String())
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { conn.Close() })
	return conn
}

// head is the start of a request from the fixture's device.
func (f *fixture) head(method, path string, length int) string {
	return fmt.Sprintf("%s %s HTTP/1.1\r\nHost: mail.example.org\r\nAuthorization: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		method, path, basic(username, f.password), length)
}

// quick sends a small request that needs one of the request slots, giving
// up soon if it gets none.
func (f *fixture) quick() error {
	f.t.Helper()
	req, _ := http.NewRequest("GET", f.http.URL+"/jmap/session", nil)
	req.Header.Set("Authorization", basic(username, f.password))
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

// A client that sends half a request and then nothing does not keep its
// place among the requests under way.
func TestAStalledRequestGivesUpItsSlot(t *testing.T) {
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.requests = make(chan struct{}, 1)
		s.stall = 200 * time.Millisecond
	})
	body := `{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Core/echo",{},"c"]]}`
	conn := f.dial()
	if _, err := io.WriteString(conn, f.head("POST", "/jmap/api", len(body))+body[:10]); err != nil {
		t.Fatal(err)
	}
	// It holds the one slot now. The next request waits for it, and gets
	// it once the server has given the first one up.
	time.Sleep(50 * time.Millisecond)
	if err := f.quick(); err != nil {
		t.Fatalf("a request after a stalled one: %v", err)
	}
}

// A request that arrives slowly, but arrives, is served, however long it
// takes in all.
func TestASlowRequestIsServed(t *testing.T) {
	const stall = time.Second
	f := newFixture(t, "https://mail.example.org", func(s *Server) { s.stall = stall })
	body := `{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Core/echo",{"slow":true},"c"]]}`
	conn := f.dial()
	if _, err := io.WriteString(conn, f.head("POST", "/jmap/api", len(body))); err != nil {
		t.Fatal(err)
	}
	// Longer than the limit in all, and never near it without a byte.
	const pieces = 8
	for i := range pieces {
		from, to := i*len(body)/pieces, (i+1)*len(body)/pieces
		if _, err := io.WriteString(conn, body[from:to]); err != nil {
			t.Fatal(err)
		}
		time.Sleep(stall / 6)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(data), `"slow":true`) {
		t.Fatalf("status %d, body %s", res.StatusCode, data)
	}
}

// A client that asks for something large and then takes none of it does
// not keep the handler, with whatever it holds, for ever. One that takes
// it slowly gets all of it, however long that takes.
func TestAnAnswerNobodyTakesIsGivenUp(t *testing.T) {
	const stall = time.Second
	big := bytes.Repeat([]byte("kittiwake "), 6<<20) // far more than the connection takes unread
	ended := make(chan error, 1)
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.stall = stall
		s.Handle("GET /jmap/big", func(w http.ResponseWriter, _ *http.Request, _ *User) {
			_, err := w.Write(big)
			ended <- err
		})
	})
	conn := f.dial()
	if _, err := io.WriteString(conn, f.head("GET", "/jmap/big", 0)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the whole answer was written to a client that read none of it")
		}
	case <-time.After(10 * stall):
		t.Fatal("the handler is still writing to a client that reads nothing")
	}

	req, _ := http.NewRequest("GET", f.http.URL+"/jmap/big", nil)
	req.Header.Set("Authorization", basic(username, f.password))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	// A piece at a time with a rest after each: twice the limit and more
	// in all, and never near the limit without a byte taken. The pieces
	// are checked as they come and not kept, so that the client is not
	// the one that stalls, growing a buffer.
	piece := make([]byte, 2<<20)
	got := 0
	started := time.Now()
	for {
		n, err := io.ReadFull(res.Body, piece)
		if !bytes.Equal(piece[:n], big[got:min(got+n, len(big))]) {
			t.Fatalf("the answer differs somewhere after %d bytes", got)
		}
		got += n
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			t.Fatalf("after %d bytes of %d: %v", got, len(big), err)
		}
		time.Sleep(stall / 12)
	}
	if got != len(big) {
		t.Fatalf("read %d bytes of %d", got, len(big))
	}
	if took := time.Since(started); took < 2*stall {
		t.Fatalf("the slow client was done in %v, which tests nothing", took)
	}
	if err := <-ended; err != nil {
		t.Fatalf("writing to a client that reads: %v", err)
	}
}

// A handler may take its time: before it reads the last of a request,
// after it has, before it answers and after.
func TestAHandlerMayTakeItsTime(t *testing.T) {
	const stall = 300 * time.Millisecond
	const longer = stall * 3 / 2
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.stall = stall
		s.Handle("POST /jmap/slow", func(w http.ResponseWriter, r *http.Request, _ *User) {
			if _, err := io.ReadAll(r.Body); err != nil {
				t.Errorf("reading the request: %v", err)
			}
			r.Body.Read(make([]byte, 1)) // nothing more to come, and no harm in asking
			select {
			case <-r.Context().Done():
				t.Error("the request was called off while its handler worked")
			case <-time.After(longer):
			}
			io.WriteString(w, "the first of it, ")
			time.Sleep(longer)
			io.WriteString(w, "and the rest")
			time.Sleep(longer)
		})
	})
	for range 2 { // the second on the connection the first one used
		req, _ := http.NewRequest("POST", f.http.URL+"/jmap/slow", strings.NewReader("a request"))
		req.Header.Set("Authorization", basic(username, f.password))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || string(got) != "the first of it, and the rest" {
			t.Fatalf("answer %q, %v", got, err)
		}
	}
}

// A handler that crashes outside a method call is reported where the
// operator looks, without the path, which may name a file.
func TestACrashedHandlerIsReported(t *testing.T) {
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.Handle("GET /jmap/download/{name}", func(http.ResponseWriter, *http.Request, *User) {
			panic("the handler fell over")
		})
	})
	req, _ := http.NewRequest("GET", f.http.URL+"/jmap/download/secret-report.pdf", nil)
	req.Header.Set("Authorization", basic(username, f.password))
	if res, err := http.DefaultClient.Do(req); err == nil {
		res.Body.Close()
		t.Fatalf("status %d from a handler that crashed, want a closed connection", res.StatusCode)
	}
	logs := f.logs.String()
	var line string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "level=ERROR") {
			line = l
		}
	}
	if !strings.Contains(line, "the handler fell over") || !strings.Contains(line, "/jmap/download/{name}") {
		t.Errorf("no error line for the crash:\n%s", logs)
	}
	if strings.Contains(line, "secret-report") {
		t.Errorf("the path is in the log: %s", line)
	}
	// The server goes on.
	if err := f.quick(); err != nil {
		t.Fatal(err)
	}
}

// A request is read once, however it is shaped.
func TestRequestShapes(t *testing.T) {
	f := newFixture(t, "https://mail.example.org")
	for _, tt := range []struct{ name, body, want string }{
		{"nothing", ``, "notJSON"},
		{"null", `null`, "notRequest"},
		{"using is null", `{"using":null,"methodCalls":[]}`, "notRequest"},
		{"calls are null", `{"using":[],"methodCalls":null}`, "notRequest"},
		{"calls are an object", `{"using":[],"methodCalls":{}}`, "notRequest"},
		{"junk after the request", `{"using":[],"methodCalls":[]} x`, "notJSON"},
	} {
		status, out := f.api(tt.body)
		if status != http.StatusBadRequest || out["type"] != "urn:ietf:params:jmap:error:"+tt.want {
			t.Errorf("%s: %d %v, want 400 %s", tt.name, status, out, tt.want)
		}
	}
}

// A reference can take in all of an earlier result, and a call can refer
// to one result as often as it likes, so calls that each take the one
// before twice over double what they hold. The arguments a call ends up
// with may be no larger than a request may be.
func TestReferencesCannotGrowPastTheRequestLimit(t *testing.T) {
	const limit = 4096
	f := newFixture(t, "https://mail.example.org", func(s *Server) {
		s.limits.MaxSizeRequest = limit
	})
	ref := `{"resultOf":"c0","name":"Core/echo","path":""}`
	refs := func(n int) string {
		var keys []string
		for i := range n {
			keys = append(keys, fmt.Sprintf(`"#k%d":%s`, i, ref))
		}
		return "{" + strings.Join(keys, ",") + "}"
	}
	// c0 is a little over 1000 bytes: three copies fit, four do not. It
	// is decoded once, whatever refers to it.
	status, out := f.api(echoes(`{"x":"`+strings.Repeat("a", 1020)+`"}`, refs(3), refs(4), refs(30)))
	if status != http.StatusOK {
		t.Fatalf("status %d: %v", status, out)
	}
	r := responses(t, out)
	for i, want := range []string{"", "", "invalidResultReference", "invalidResultReference"} {
		if got := errorOf(r[i]); got != want {
			t.Errorf("call %d: %v, want %q", i, r[i][0], want)
		}
	}
	if desc, _ := r[2][1].(map[string]any)["description"].(string); !strings.Contains(desc, fmt.Sprint(limit)) {
		t.Errorf("the error does not say why: %q", desc)
	}
}

// A key may start with "#" written as an escape, and is a reference all
// the same.
func TestAnEscapedReferenceIsResolved(t *testing.T) {
	earlier := []*response{{name: "Core/echo", id: "a", args: json.RawMessage(`{"v":[1,2]}`)}}
	got, err := resolveReferences(json.RawMessage(`{"\u0023x":{"resultOf":"a","name":"Core/echo","path":"/v"}}`), earlier, 1<<20, new(int64(1<<20)))
	if err != nil || string(got) != `{"x":[1,2]}` {
		t.Errorf("got %s, %v", got, err)
	}
}

// An argument whose name starts with "#" can be given by reference, and
// what the reference gives is not taken for a reference in turn.
func TestAResolvedNameStartingWithHashIsLeftAlone(t *testing.T) {
	earlier := []*response{{name: "Core/echo", id: "a", args: json.RawMessage(`{"v":1}`)}}
	args := json.RawMessage(`{"##x":{"resultOf":"a","name":"Core/echo","path":"/v"},"a":1}`)
	got, err := resolveReferences(args, earlier, 1<<20, new(int64(1<<20)))
	if err != nil || string(got) != `{"#x":1,"a":1}` {
		t.Errorf("got %s, %v", got, err)
	}
}

// The limit holds for the arguments as a whole, not only for what the
// references bring.
func TestResolvedArgumentsAreMeasuredWhole(t *testing.T) {
	earlier := []*response{{name: "Core/echo", id: "a", args: json.RawMessage(`{"v":"` + strings.Repeat("b", 200) + `"}`)}}
	args := json.RawMessage(`{"pad":"` + strings.Repeat("a", 4000) + `","#v":{"resultOf":"a","name":"Core/echo","path":"/v"}}`)
	if _, err := resolveReferences(args, earlier, 4096, new(int64(1<<20))); err == nil {
		t.Error("arguments over the limit were let through")
	}
	if _, err := resolveReferences(args, earlier, 8192, new(int64(1<<20))); err != nil {
		t.Errorf("arguments under the limit: %v", err)
	}
}

// Resolution stops once what it has resolved is over the limit, rather
// than resolving every reference first: a call can name one large result
// many thousands of times over. References are resolved in the order of
// their names, so the one that cannot be is never reached.
func TestResolutionStopsAtTheLimit(t *testing.T) {
	earlier := []*response{{name: "Core/echo", id: "a", args: json.RawMessage(`{"v":"` + strings.Repeat("b", 3000) + `"}`)}}
	var refs []string
	for i := range 10 {
		refs = append(refs, fmt.Sprintf(`"#v%d":{"resultOf":"a","name":"Core/echo","path":"/v"}`, i))
	}
	refs = append(refs, `"#zz":{"resultOf":"nope","name":"Core/echo","path":"/v"}`)
	args := json.RawMessage("{" + strings.Join(refs, ",") + "}")
	_, err := resolveReferences(args, earlier, 4096, new(int64(1<<20)))
	var me *MethodError
	if !errors.As(err, &me) || !strings.Contains(me.Description, "4096") {
		t.Errorf("resolution went on past the limit: %v", err)
	}
}

// echoes is a request of Core/echo calls, c0 onwards, each with the given
// arguments.
func echoes(args ...string) string {
	var calls []string
	for i, a := range args {
		calls = append(calls, fmt.Sprintf(`["Core/echo",%s,"c%d"]`, a, i))
	}
	return `{"using":["urn:ietf:params:jmap:core"],"methodCalls":[` + strings.Join(calls, ",") + `]}`
}

// errorOf is the type of an error response, or "" for another.
func errorOf(r []any) string {
	if r[0] != "error" {
		return ""
	}
	typ, _ := r[1].(map[string]any)["type"].(string)
	return typ
}

// Every response of a request is held until its last call is done. Once
// they come to more than the server allows, the calls left are refused.
func TestTheAnswersOfARequestAreBounded(t *testing.T) {
	f := newFixture(t, "https://mail.example.org", func(s *Server) { s.answers = 1000 })
	big := `{"x":"` + strings.Repeat("a", 600) + `"}`
	status, out := f.api(echoes(big, big, `{}`, big))
	if status != http.StatusOK {
		t.Fatalf("status %d: %v", status, out)
	}
	r := responses(t, out)
	// The second answer passes the limit, and is the last one given.
	for i, want := range []string{"", "", "requestTooLarge", "requestTooLarge"} {
		if got := errorOf(r[i]); got != want || r[i][2] != fmt.Sprintf("c%d", i) {
			t.Errorf("call %d: %v, want %q", i, r[i][0], want)
		}
	}
	if desc, _ := r[2][1].(map[string]any)["description"].(string); !strings.Contains(desc, "1000") {
		t.Errorf("the error does not say why: %q", desc)
	}
}

// A response referred to is decoded and kept for the rest of the request.
// What one request may have decoded is bounded; a response already decoded
// costs nothing to refer to again.
func TestReferencesDecodeSoMuchAndNoMore(t *testing.T) {
	const limit = 4096
	f := newFixture(t, "https://mail.example.org", func(s *Server) { s.limits.MaxSizeRequest = limit })
	ref := func(call, path string) string {
		return fmt.Sprintf(`{"resultOf":"%s","name":"Core/echo","path":"%s"}`, call, path)
	}
	status, out := f.api(echoes(
		`{"x":"`+strings.Repeat("a", 1500)+`"}`,           // about 1500 bytes
		`{"#a":`+ref("c0", "")+`,"#b":`+ref("c0", "")+`}`, // decodes c0; about 3000 bytes
		`{"#a":`+ref("c1", "/a")+`}`,                      // would decode c1 as well
		`{"#a":`+ref("c0", "/x")+`}`,                      // c0 again
	))
	if status != http.StatusOK {
		t.Fatalf("status %d: %v", status, out)
	}
	r := responses(t, out)
	for i, want := range []string{"", "", "invalidResultReference", ""} {
		if got := errorOf(r[i]); got != want {
			t.Errorf("call %d: %v, want %q", i, r[i], want)
		}
	}
}

// Where several references cannot be resolved, the first by name is the
// one reported, every time.
func TestTheSameFailingReferenceIsReported(t *testing.T) {
	earlier := []*response{{name: "Core/echo", id: "a", args: json.RawMessage(`{"v":1}`)}}
	args := json.RawMessage(`{"#b":{"resultOf":"nope","name":"Core/echo","path":"/v"},"#a":{"resultOf":"a","name":"Core/echo","path":"/w"}}`)
	_, err := resolveReferences(args, earlier, 1<<20, new(int64(1<<20)))
	var me *MethodError
	if !errors.As(err, &me) || !strings.Contains(me.Description, "leads nowhere") {
		t.Errorf("got %v, want the error of #a", err)
	}
}
