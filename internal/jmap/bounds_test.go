package jmap

import (
	"bufio"
	"bytes"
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
