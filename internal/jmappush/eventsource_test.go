package jmappush

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/store"
)

// event is one server-sent event.
type event struct {
	name, id, data string
}

// eventStream is an open event source, read in the background.
type eventStream struct {
	t      *testing.T
	events chan event
	ended  chan struct{}
	cancel context.CancelFunc
}

// open connects to the event source as a device. lastID, if not empty, is
// sent as Last-Event-ID.
func (f *fixture) open(device, query, lastID string) *eventStream {
	f.t.Helper()
	res, err := f.openRaw(device, query, lastID)
	if err != nil {
		f.t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		f.t.Fatalf("status %d, type %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &eventStream{t: f.t, events: make(chan event, 100), ended: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(s.ended)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		var e event
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if e.name != "" || e.data != "" {
					s.events <- e
				}
				e = event{}
			case strings.HasPrefix(line, ":"):
			case strings.HasPrefix(line, "event: "):
				e.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				e.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				e.data += strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	go func() {
		<-ctx.Done()
		res.Body.Close()
	}()
	f.t.Cleanup(cancel)
	return s
}

func (f *fixture) openRaw(device, query, lastID string) (*http.Response, error) {
	req, err := http.NewRequest("GET", f.http.URL+"/jmap/eventsource?"+query, nil)
	if err != nil {
		return nil, err
	}
	if device != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+f.passwords[device])))
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	return http.DefaultClient.Do(req)
}

// next waits for the next event.
func (s *eventStream) next() event {
	s.t.Helper()
	select {
	case e := <-s.events:
		return e
	case <-s.ended:
		s.t.Fatal("the stream ended")
	case <-time.After(15 * time.Second):
		s.t.Fatal("no event came")
	}
	return event{}
}

// none checks that no event comes for a while.
func (s *eventStream) none() {
	s.t.Helper()
	select {
	case e := <-s.events:
		s.t.Fatalf("an event came: %+v", e)
	case <-time.After(200 * time.Millisecond):
	}
}

// waitEnd waits for the server to end the stream.
func (s *eventStream) waitEnd() {
	s.t.Helper()
	select {
	case <-s.ended:
	case <-time.After(15 * time.Second):
		s.t.Fatal("the stream did not end")
	}
}

func (f *fixture) stateEvent(e event, want map[string]string) {
	f.t.Helper()
	if e.name != "state" || e.id == "" {
		f.t.Fatalf("not a state event with an id: %+v", e)
	}
	var msg map[string]any
	if err := json.Unmarshal([]byte(e.data), &msg); err != nil {
		f.t.Fatalf("data %q", e.data)
	}
	wantMsg := map[string]any{"@type": "StateChange", "changed": map[string]any{f.acct.ID(): want}}
	if !equalJSON(msg, wantMsg) {
		f.t.Errorf("state event %v, want %v", msg, wantMsg)
	}
}

func TestEventSource(t *testing.T) {
	f := newFixture(t, options{})
	f.deliver()
	s := f.open("phone", "types=Email&closeafter=no&ping=0", "")
	s.none() // nothing on connecting

	f.deliver()
	f.stateEvent(s.next(), map[string]string{"Email": f.states().Email})
	f.markSeen(1)
	f.stateEvent(s.next(), map[string]string{"Email": f.states().Email})
	s.none()

	all := f.open("phone", "types=*&closeafter=no&ping=0", "")
	f.deliver()
	st := f.states()
	f.stateEvent(all.next(), map[string]string{"Email": st.Email, "Mailbox": st.Mailbox, "Thread": st.Thread, "EmailDelivery": st.EmailDelivery})
	f.stateEvent(s.next(), map[string]string{"Email": st.Email})

	// A type that did not move is not mentioned, and one nobody asked
	// for brings no event.
	delivery := f.open("phone", "types=EmailDelivery,Thread&closeafter=no&ping=0", "")
	f.markSeen(2)
	delivery.none()
	f.deliver()
	st = f.states()
	f.stateEvent(delivery.next(), map[string]string{"EmailDelivery": st.EmailDelivery, "Thread": st.Thread})
}

func TestEventSourceCloseAfterState(t *testing.T) {
	f := newFixture(t, options{})
	s := f.open("phone", "types=*&closeafter=state&ping=0", "")
	s.none()
	f.deliver()
	if e := s.next(); e.name != "state" {
		t.Fatalf("event %+v", e)
	}
	s.waitEnd()
}

func TestEventSourcePing(t *testing.T) {
	f := newFixture(t, options{})
	s := f.open("phone", "types=*&closeafter=no&ping=1", "")
	e := s.next()
	if e.name != "ping" || e.id != "" || e.data != `{"interval":1}` {
		t.Errorf("ping %+v: it carries the interval and no id", e)
	}
	if e := s.next(); e.name != "ping" {
		t.Errorf("the second ping: %+v", e)
	}

	// The interval is kept within bounds, and the ping says what it is.
	s = f.open("phone", "types=*&closeafter=no&ping=0", "")
	s.none()
	params, err := readEventParams(httptestRequest("/jmap/eventsource?types=*&closeafter=no&ping=100000"))
	if err != nil || params.ping != maxPing {
		t.Errorf("ping=100000 became %d, %v", params.ping, err)
	}
}

func httptestRequest(target string) *http.Request {
	r, _ := http.NewRequest("GET", target, nil)
	return r
}

// A client that comes back with the id of the last event it saw is told
// what changed since, at once.
func TestEventSourceResume(t *testing.T) {
	f := newFixture(t, options{})
	s := f.open("phone", "types=Email&closeafter=no&ping=0", "")
	f.deliver()
	e := s.next()
	s.cancel()
	s.waitEnd()

	// Nothing changed: nothing to tell.
	again := f.open("phone", "types=Email&closeafter=no&ping=0", e.id)
	again.none()
	again.cancel()

	f.deliver()
	f.markSeen(1)
	resumed := f.open("phone", "types=Email&closeafter=no&ping=0", e.id)
	f.stateEvent(resumed.next(), map[string]string{"Email": f.states().Email})

	// An identity changing is told of to a stream that wants every type.
	every := f.open("phone", "types=*&closeafter=no&ping=0", "")
	if _, err := f.idx.AddIdentity(context.Background(), store.Identity{Email: "alias@example.org"}); err != nil {
		t.Fatal(err)
	}
	f.stateEvent(every.next(), map[string]string{"Identity": f.states().Identity})
	resumed.none()

	// An id made before identities and submissions were told of still
	// resumes; what it does not hold counts as changed.
	st := f.states()
	old := f.acct.ID() + ":" + st.Mailbox + "," + st.Email + "," + st.Thread + "," + st.EmailDelivery
	f.stateEvent(f.open("phone", "types=*&closeafter=no&ping=0", old).next(),
		map[string]string{"Identity": st.Identity, "EmailSubmission": st.EmailSubmission})
	f.open("phone", "types=Email&closeafter=no&ping=0", old).none()

	// An id from elsewhere is ignored.
	for _, id := range []string{"nonsense", "aother:1,2,3,4", f.acct.ID() + ":1,2"} {
		f.open("phone", "types=*&closeafter=no&ping=0", id).none()
	}
}

func TestEventSourceRefuses(t *testing.T) {
	f := newFixture(t, options{})
	for _, query := range []string{"types=*&closeafter=maybe&ping=0", "types=*&closeafter=no&ping=soon", "types=*&closeafter=no&ping=-1"} {
		res, err := f.openRaw("phone", query, "")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d", query, res.StatusCode)
		}
	}
	res, err := f.openRaw("", "types=*&closeafter=no&ping=0", "")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("without signing in: status %d", res.StatusCode)
	}
}

// Open streams do not hold up API requests, and a device that opens too
// many loses its oldest.
func TestEventSourceLimits(t *testing.T) {
	f := newFixture(t, options{})
	var phone []*eventStream
	for range streamsPerDevice {
		phone = append(phone, f.open("phone", "types=*&closeafter=no&ping=0", ""))
		f.open("tablet", "types=*&closeafter=no&ping=0", "")
	}
	if 2*streamsPerDevice < f.srv.Limits().MaxConcurrentRequests {
		t.Fatalf("the test needs more streams than request slots")
	}
	done := make(chan struct{})
	go func() {
		f.call("phone", "PushSubscription/get", map[string]any{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("an API request waited for the event streams")
	}

	newest := f.open("phone", "types=*&closeafter=no&ping=0", "")
	phone[0].waitEnd()
	f.deliver()
	if e := newest.next(); e.name != "state" {
		t.Errorf("the newest stream: %+v", e)
	}
	if e := phone[1].next(); e.name != "state" {
		t.Errorf("the second oldest: %+v", e)
	}
}

// Streams end when the pusher stops, so that the server can shut down.
func TestEventSourceEndsWithThePusher(t *testing.T) {
	f := newFixture(t, options{})
	s := f.open("phone", "types=*&closeafter=no&ping=0", "")
	f.stop()
	s.waitEnd()
}

// Removing a device ends what it is told: its streams end at the next
// thing they would have said, without saying it. Other devices hear on.
func TestEventSourceEndsWithItsDevice(t *testing.T) {
	f := newFixture(t, options{})
	quiet := f.open("phone", "types=*&closeafter=no&ping=0", "")
	pinged := f.open("phone", "types=Identity&closeafter=no&ping=1", "")
	other := f.open("tablet", "types=Email&closeafter=no&ping=0", "")
	if e := pinged.next(); e.name != "ping" {
		t.Fatalf("event %+v", e)
	}
	if err := f.idx.RemoveDevice(context.Background(), "phone"); err != nil {
		t.Fatal(err)
	}
	// A device made again under the name is another device, with another
	// password. When a device was made is kept to the second.
	time.Sleep(1100 * time.Millisecond)
	if _, err := f.idx.AddDevice(context.Background(), "phone"); err != nil {
		t.Fatal(err)
	}
	pinged.waitEnd()
	f.deliver()
	quiet.waitEnd()
	for _, s := range []*eventStream{quiet, pinged} {
		select {
		case e := <-s.events:
			t.Errorf("a removed device was told %+v", e)
		default:
		}
	}
	f.stateEvent(other.next(), map[string]string{"Email": f.states().Email})
}
