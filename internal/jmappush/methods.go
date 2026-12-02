package jmappush

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
	"github.com/gureetk/kittiwake/internal/webpush"
)

// The properties of a PushSubscription (RFC 8620, section 7.2). The
// address and keys are never returned: asking for them is forbidden.
var (
	readable   = []string{"id", "deviceClientId", "verificationCode", "expires", "types"}
	unreadable = map[string]bool{"url": true, "keys": true}
)

// utcDate is the form of a JMAP UTCDate.
const utcDate = "2006-01-02T15:04:05Z"

// home returns the account a user's subscriptions are kept in. A user has
// one account, and subscriptions belong to the device, not to an account.
func home(call *jmap.Call) *jmap.Account { return call.User.Accounts()[0] }

// get is PushSubscription/get: the standard /get, without an account or
// a state, and only for the subscriptions the calling device made.
func (p *Pusher) get(ctx context.Context, call *jmap.Call) (any, error) {
	var args struct {
		IDs        *[]string `json:"ids"`
		Properties *[]string `json:"properties"`
	}
	if err := call.Decode(&args); err != nil {
		return nil, err
	}
	props := readable
	if args.Properties != nil {
		props = []string{"id"}
		for _, name := range *args.Properties {
			switch {
			case unreadable[name]:
				return nil, &jmap.MethodError{Type: "forbidden", Description: name + " is never returned"}
			case !slices.Contains(readable, name):
				return nil, &jmap.MethodError{Type: "invalidArguments", Description: fmt.Sprintf("%q is not a property of PushSubscription", name)}
			case name != "id":
				props = append(props, name)
			}
		}
	}
	if args.IDs != nil && len(*args.IDs) > p.server.Limits().MaxObjectsInGet {
		return nil, &jmap.MethodError{Type: "requestTooLarge"}
	}

	subs, err := home(call).Index.Subscriptions(ctx, call.User.Device())
	if err != nil {
		return nil, err
	}
	list := []map[string]any{}
	notFound := []string{}
	if args.IDs == nil {
		for _, sub := range subs {
			list = append(list, object(sub, props))
		}
	} else {
		for _, id := range *args.IDs {
			resolved, _ := call.ResolveID(id)
			if sub, ok := find(subs, resolved); ok {
				list = append(list, object(sub, props))
			} else {
				notFound = append(notFound, id)
			}
		}
	}
	return map[string]any{"list": list, "notFound": notFound}, nil
}

// object writes a subscription as JMAP has it.
func object(sub store.Subscription, props []string) map[string]any {
	out := make(map[string]any, len(props))
	for _, name := range props {
		switch name {
		case "id":
			out[name] = sub.ID
		case "deviceClientId":
			out[name] = sub.ClientID
		case "verificationCode":
			if sub.Verified {
				out[name] = sub.Code
			} else {
				out[name] = nil
			}
		case "expires":
			out[name] = dateOrNull(sub.Expires)
		case "types":
			if sub.Types == nil {
				out[name] = nil
			} else {
				out[name] = sub.Types
			}
		}
	}
	return out
}

func dateOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(utcDate)
}

func find(subs []store.Subscription, id string) (store.Subscription, bool) {
	for _, sub := range subs {
		if sub.ID == id {
			return sub, true
		}
	}
	return store.Subscription{}, false
}

// setError is a JMAP SetError (RFC 8620, section 5.3).
type setError struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Properties  []string `json:"properties,omitempty"`
}

func invalid(property, format string, args ...any) *setError {
	return &setError{Type: "invalidProperties", Properties: []string{property}, Description: fmt.Sprintf(format, args...)}
}

// set is PushSubscription/set: the standard /set, without an account or
// states. Creating a subscription posts a verification message to it.
func (p *Pusher) set(ctx context.Context, call *jmap.Call) (any, error) {
	var args struct {
		Create  map[string]json.RawMessage `json:"create"`
		Update  map[string]json.RawMessage `json:"update"`
		Destroy []string                   `json:"destroy"`
	}
	if err := call.Decode(&args); err != nil {
		return nil, err
	}
	if len(args.Create)+len(args.Update)+len(args.Destroy) > p.server.Limits().MaxObjectsInSet {
		return nil, &jmap.MethodError{Type: "requestTooLarge"}
	}

	a := home(call)
	device := call.User.Device()
	created := map[string]any{}
	notCreated := map[string]*setError{}
	for _, creationID := range sortedKeys(args.Create) {
		result, serr, err := p.create(ctx, call, a, device, args.Create[creationID])
		if err != nil {
			return nil, err
		}
		if serr != nil {
			notCreated[creationID] = serr
			continue
		}
		created[creationID] = result
		call.Created(creationID, result["id"].(string))
	}

	updated := map[string]any{}
	notUpdated := map[string]*setError{}
	for _, id := range sortedKeys(args.Update) {
		result, serr, err := p.update(ctx, call, a, device, id, args.Update[id])
		if err != nil {
			return nil, err
		}
		if serr != nil {
			notUpdated[id] = serr
			continue
		}
		updated[id] = result
	}

	destroyed := []string{}
	notDestroyed := map[string]*setError{}
	for _, id := range args.Destroy {
		resolved, ok := call.ResolveID(id)
		if !ok {
			notDestroyed[id] = &setError{Type: "notFound"}
			continue
		}
		err := a.Index.RemoveSubscription(ctx, device, resolved)
		if errors.Is(err, store.ErrNoSubscription) {
			notDestroyed[id] = &setError{Type: "notFound"}
			continue
		}
		if err != nil {
			return nil, err
		}
		p.forget(resolved)
		destroyed = append(destroyed, resolved)
	}

	return map[string]any{
		"created":      nullIfEmpty(created),
		"updated":      nullIfEmpty(updated),
		"destroyed":    nullIfEmptyList(destroyed),
		"notCreated":   nullIfEmpty(notCreated),
		"notUpdated":   nullIfEmpty(notUpdated),
		"notDestroyed": nullIfEmpty(notDestroyed),
	}, nil
}

// create makes one subscription. A problem with what the client sent is a
// *setError; any other error ends the call.
func (p *Pusher) create(ctx context.Context, call *jmap.Call, a *jmap.Account, device string, raw json.RawMessage) (map[string]any, *setError, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, &setError{Type: "invalidProperties", Description: "a PushSubscription is an object"}, nil
	}
	for name := range fields {
		switch name {
		case "deviceClientId", "url", "keys", "verificationCode", "expires", "types":
		case "id":
			return nil, invalid(name, "the server chooses the id"), nil
		default:
			return nil, invalid(name, "%q is not a property of PushSubscription", name), nil
		}
	}

	sub := store.Subscription{Device: device, Code: newCode()}
	if err := json.Unmarshal(fields["deviceClientId"], &sub.ClientID); err != nil || sub.ClientID == "" || len(sub.ClientID) > 1000 {
		return nil, invalid("deviceClientId", "deviceClientId must be a string of 1 to 1000 octets"), nil
	}
	if err := json.Unmarshal(fields["url"], &sub.URL); err != nil || sub.URL == "" || len(sub.URL) > maxURL {
		return nil, invalid("url", "url must be a string of 1 to %d octets", maxURL), nil
	}
	if err := p.sender.Check(sub.URL); err != nil {
		return nil, invalid("url", "push messages cannot go to that address: %v", err), nil
	}
	keys, serr := p.readKeys(fields["keys"])
	if serr != nil {
		return nil, serr, nil
	}
	sub.Keys = keys
	if code, ok := fields["verificationCode"]; ok && !isNull(code) {
		return nil, invalid("verificationCode", "verificationCode is set once the server has sent it"), nil
	}
	var asked time.Time
	if sub.Expires, asked, serr = readExpires(fields["expires"], time.Now()); serr != nil {
		return nil, serr, nil
	}
	if sub.Types, serr = readTypes(fields["types"]); serr != nil {
		return nil, serr, nil
	}

	id, err := a.Index.AddSubscription(ctx, sub)
	if errors.Is(err, store.ErrTooManySubscriptions) {
		return nil, &setError{Type: "overQuota", Description: fmt.Sprintf("a device may have at most %d push subscriptions", store.MaxSubscriptions)}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	sub.ID = id
	p.log.Info("a push subscription was made", "account", a.Name, "device", device, "subscription", id,
		"encrypted", sub.Keys != nil)

	select {
	case p.verifications <- verification{account: a, sub: sub}:
	default:
		p.log.Warn("too many push verifications are waiting; this one is not sent", "account", a.Name, "subscription", id)
	}

	result := map[string]any{"id": id}
	if !sub.Expires.Equal(asked) {
		result["expires"] = dateOrNull(sub.Expires)
	}
	return result, nil, nil
}

// update changes one subscription.
func (p *Pusher) update(ctx context.Context, call *jmap.Call, a *jmap.Account, device, id string, raw json.RawMessage) (any, *setError, error) {
	resolved, ok := call.ResolveID(id)
	if !ok {
		return nil, &setError{Type: "notFound"}, nil
	}
	subs, err := a.Index.Subscriptions(ctx, device)
	if err != nil {
		return nil, nil, err
	}
	sub, ok := find(subs, resolved)
	if !ok {
		return nil, &setError{Type: "notFound"}, nil
	}

	var patch map[string]json.RawMessage
	if err := json.Unmarshal(raw, &patch); err != nil || patch == nil {
		return nil, &setError{Type: "invalidPatch", Description: "a patch is an object"}, nil
	}
	newlyVerified := false
	var asked time.Time
	capped := false
	for _, name := range sortedKeys(patch) {
		value := patch[name]
		switch {
		case strings.Contains(name, "/"):
			return nil, &setError{Type: "invalidPatch", Description: "a push subscription's properties are set whole"}, nil
		case name == "id" || name == "deviceClientId" || name == "url" || name == "keys":
			return nil, invalid(name, "%s cannot be changed; make a new subscription instead", name), nil
		case name == "verificationCode":
			var code string
			if err := json.Unmarshal(value, &code); err != nil || subtle.ConstantTimeCompare([]byte(code), []byte(sub.Code)) != 1 {
				return nil, invalid(name, "that is not the code sent to the subscription"), nil
			}
			newlyVerified = !sub.Verified
			sub.Verified = true
		case name == "expires":
			var serr *setError
			if sub.Expires, asked, serr = readExpires(value, time.Now()); serr != nil {
				return nil, serr, nil
			}
			capped = !sub.Expires.Equal(asked)
		case name == "types":
			var serr *setError
			if sub.Types, serr = readTypes(value); serr != nil {
				return nil, serr, nil
			}
		default:
			return nil, invalid(name, "%q is not a property of PushSubscription", name), nil
		}
	}

	if err := a.Index.UpdateSubscription(ctx, sub); errors.Is(err, store.ErrNoSubscription) {
		return nil, &setError{Type: "notFound"}, nil
	} else if err != nil {
		return nil, nil, err
	}
	if newlyVerified {
		p.log.Info("a push subscription was verified", "account", a.Name, "device", device, "subscription", sub.ID)
		p.verified(ctx, a, sub)
	}
	if capped {
		return map[string]any{"expires": dateOrNull(sub.Expires)}, nil, nil
	}
	return nil, nil, nil
}

// readKeys reads the keys property: the device's encryption keys, which
// every subscription needs unless plain messages are allowed.
func (p *Pusher) readKeys(raw json.RawMessage) (*store.PushKeys, *setError) {
	if raw == nil || isNull(raw) {
		if !p.plaintext {
			return nil, invalid("keys", "this server sends push messages encrypted only, so keys are needed")
		}
		return nil, nil
	}
	var keys store.PushKeys
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, invalid("keys", "keys must be an object with p256dh and auth")
	}
	if _, err := webpush.ParseKeys(keys.P256DH, keys.Auth); err != nil {
		return nil, invalid("keys", "the keys cannot be used: %v", err)
	}
	return &keys, nil
}

// readExpires reads an expiry. It returns the expiry to keep, which is
// MaxExpiry from now if none was asked for or a later one was, and the one
// asked for, which is zero for none.
func readExpires(raw json.RawMessage, now time.Time) (keep, asked time.Time, serr *setError) {
	if raw == nil || isNull(raw) {
		return now.Add(MaxExpiry).Truncate(time.Second), time.Time{}, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return time.Time{}, time.Time{}, invalid("expires", "expires must be a UTCDate or null")
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, time.Time{}, invalid("expires", "expires must be a UTCDate or null")
	}
	asked = at.UTC()
	if !asked.After(now) {
		return time.Time{}, time.Time{}, invalid("expires", "expires is in the past")
	}
	keep = asked
	if limit := now.Add(MaxExpiry); keep.After(limit) {
		keep = limit
	}
	// Kept to the second, as it is written back.
	return keep.Truncate(time.Second), asked, nil
}

// readTypes reads the list of types a subscription wants. Types the
// server does not know are kept and never heard of.
func readTypes(raw json.RawMessage) ([]string, *setError) {
	if raw == nil || isNull(raw) {
		return nil, nil
	}
	var types []string
	if err := json.Unmarshal(raw, &types); err != nil || types == nil {
		return nil, invalid("types", "types must be a list of type names or null")
	}
	if len(types) > maxTypes || slices.ContainsFunc(types, func(t string) bool { return len(t) > maxTypeName }) {
		return nil, invalid("types", "types may list at most %d names of at most %d octets each", maxTypes, maxTypeName)
	}
	return types, nil
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

func nullIfEmpty[V any](m map[string]V) any {
	if len(m) == 0 {
		return nil
	}
	return m
}

func nullIfEmptyList(list []string) any {
	if len(list) == 0 {
		return nil
	}
	return list
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
