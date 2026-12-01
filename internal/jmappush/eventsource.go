package jmappush

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gureetk/kittiwake/internal/jmap"
)

// The event source (RFC 8620, section 7.3) is the other way to hear of
// changes: a client that can keep a connection open reads them as a
// stream of server-sent events, without a push server in between.

const (
	// eventsPath is where the event source is. The session resource
	// announces it.
	eventsPath = "/jmap/eventsource"

	// minPing and maxPing bound the interval between pings a client may
	// ask for. RFC 8620 says a server's lowest may not be above 30 seconds
	// nor its highest below 300.
	minPing = 1
	maxPing = 900

	// streamsPerDevice is how many event streams one device may have open.
	// A device that opens another closes its oldest: a phone that changed
	// networks leaves connections behind that look open for a while.
	streamsPerDevice = 4

	// maxStreams is how many event streams may be open in all.
	maxStreams = 64

	// writeWait bounds each write to a stream. A client that does not read
	// for that long is gone.
	writeWait = 30 * time.Second
)

// stream is one open event stream.
type stream struct {
	device string // account and device, as one key
	cancel context.CancelFunc
}

// openStream registers a stream for a device, closing the device's oldest
// if it has too many. It reports false if the server has too many in all.
func (p *Pusher) openStream(key string, cancel context.CancelFunc) (*stream, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open >= maxStreams {
		return nil, false
	}
	s := &stream{device: key, cancel: cancel}
	list := append(p.streams[key], s)
	if len(list) > streamsPerDevice {
		list[0].cancel()
		list = list[1:]
	}
	p.streams[key] = list
	p.open++
	return s, true
}

func (p *Pusher) closeStream(s *stream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := p.streams[s.device]
	for i, other := range list {
		if other == s {
			p.streams[s.device] = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(p.streams[s.device]) == 0 {
		delete(p.streams, s.device)
	}
	p.open--
}

// eventParams are the event source's query parameters.
type eventParams struct {
	types      []string // nil for all
	closeAfter bool
	ping       int // seconds, 0 for none
}

func readEventParams(r *http.Request) (eventParams, error) {
	q := r.URL.Query()
	var params eventParams
	switch t := strings.TrimSpace(q.Get("types")); t {
	case "", "*":
	default:
		params.types = []string{}
		for _, name := range strings.Split(t, ",") {
			if name = strings.TrimSpace(name); name != "" {
				params.types = append(params.types, name)
			}
		}
	}
	switch q.Get("closeafter") {
	case "", "no":
	case "state":
		params.closeAfter = true
	default:
		return params, fmt.Errorf("closeafter must be state or no")
	}
	if v := q.Get("ping"); v != "" {
		n, err := strconv.ParseUint(v, 10, 31)
		if err != nil {
			return params, fmt.Errorf("ping must be a number of seconds")
		}
		params.ping = int(n)
		if params.ping != 0 {
			params.ping = min(max(params.ping, minPing), maxPing)
		}
	}
	return params, nil
}

// eventTypes are the types an event id holds the states of, in order.
var eventTypes = []string{"Mailbox", "Email", "Thread", "EmailDelivery", "Identity", "EmailSubmission"}

// eventID encodes an account's states, so that a client that reconnects
// with it as Last-Event-ID can be told what it missed.
func eventID(account string, states map[string]string) string {
	parts := make([]string, len(eventTypes))
	for i, t := range eventTypes {
		parts[i] = states[t]
	}
	return account + ":" + strings.Join(parts, ",")
}

// parseEventID reads an event id made by eventID for the given account.
// An id from before identities and submissions were told of holds the
// first four states only; the others then count as changed.
func parseEventID(id, account string) (map[string]string, bool) {
	rest, ok := strings.CutPrefix(id, account+":")
	if !ok {
		return nil, false
	}
	parts := strings.Split(rest, ",")
	if len(parts) != len(eventTypes) && len(parts) != 4 {
		return nil, false
	}
	states := make(map[string]string, len(eventTypes))
	for i, t := range eventTypes {
		if i < len(parts) {
			states[t] = parts[i]
		}
	}
	return states, true
}

// deviceMade returns when the device with the given name was given its
// password, and false if there is no such device, or no telling.
func deviceMade(ctx context.Context, a *jmap.Account, name string) (time.Time, bool) {
	devices, err := a.Index.Devices(ctx)
	if err != nil {
		return time.Time{}, false
	}
	for _, d := range devices {
		if d.Name == name {
			return d.Created, true
		}
	}
	return time.Time{}, false
}

// serveEvents is the event source.
func (p *Pusher) serveEvents(w http.ResponseWriter, r *http.Request, u *jmap.User) {
	params, err := readEventParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a := u.Accounts()[0]
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s, ok := p.openStream(a.ID()+"/"+u.Device(), cancel)
	if !ok {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many event streams are open", http.StatusServiceUnavailable)
		return
	}
	defer p.closeStream(s)
	stop := context.AfterFunc(p.quit, cancel)
	defer stop()

	// Asked for before the states are read, so that no change is missed.
	changed := a.Index.Changed()
	states, err := a.Index.States(ctx)
	if err != nil {
		p.logFailure(ctx, "reading the index for an event stream failed", "account", a.Name, "error", err)
		http.Error(w, "the server could not read the index", http.StatusInternalServerError)
		return
	}
	// The device as it is now. A stream is told nothing more once its
	// device has been removed, or removed and made again under its name.
	made, ok := deviceMade(ctx, a, u.Device())
	if !ok {
		http.Error(w, "sign-in required", http.StatusUnauthorized)
		return
	}
	signedIn := func() bool {
		now, ok := deviceMade(ctx, a, u.Device())
		return ok && now.Equal(made)
	}
	current := allTypes(states)
	last := current
	resumed := false
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		last, resumed = parseEventID(id, a.ID())
		if !resumed {
			last = current
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no") // for a proxy that would hold the stream back
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	// The connection may serve another request afterwards.
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	write := func(event string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(writeWait))
		if _, err := fmt.Fprint(w, event); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !write(": kittiwake\n\n") { // a comment, so that the client sees the stream open
		return
	}
	p.log.Debug("an event stream opened", "account", a.Name, "device", u.Device(), "ping", params.ping, "closeafter", params.closeAfter)
	defer p.log.Debug("an event stream closed", "account", a.Name, "device", u.Device())

	// tell sends a state event if a type the client wants has moved.
	// It reports whether the stream is to end.
	tell := func() bool {
		diff := wanted(changes(last, current), params.types)
		if len(diff) == 0 {
			last = current
			return false
		}
		data, _ := json.Marshal(stateChange{Type: "StateChange", Changed: map[string]map[string]string{a.ID(): diff}})
		if !write("event: state\nid: " + eventID(a.ID(), current) + "\ndata: " + string(data) + "\n\n") {
			return true
		}
		last = current
		return params.closeAfter
	}
	if resumed && tell() {
		return
	}

	var ping <-chan time.Time
	var pinger *time.Ticker
	if params.ping > 0 {
		pinger = time.NewTicker(time.Duration(params.ping) * time.Second)
		defer pinger.Stop()
		ping = pinger.C
	}
	pingData := fmt.Sprintf("event: ping\ndata: {\"interval\":%d}\n\n", params.ping)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping:
			if !signedIn() || !write(pingData) {
				return
			}
		case <-changed:
			// Changes of one sync come together.
			select {
			case <-ctx.Done():
				return
			case <-time.After(p.merge):
			}
			changed = a.Index.Changed()
			if !signedIn() {
				return
			}
			states, err := a.Index.States(ctx)
			if err != nil {
				p.logFailure(ctx, "reading the index for an event stream failed", "account", a.Name, "error", err)
				return
			}
			current = allTypes(states)
			if tell() {
				return
			}
			if pinger != nil {
				pinger.Reset(time.Duration(params.ping) * time.Second)
			}
		}
	}
}
