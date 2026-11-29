package jmapmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

var identityProperties = []string{"id", "name", "email", "replyTo", "bcc", "textSignature", "htmlSignature", "mayDelete"}

const (
	// maxIdentityName is the longest name an identity may have, in bytes.
	maxIdentityName = 1024
	// maxSignature is the longest signature, in bytes.
	maxSignature = 64 << 10
	// maxIdentityAddresses is how many addresses replyTo and bcc may hold
	// each.
	maxIdentityAddresses = 100
	// maxAddress is the longest address, in bytes (RFC 5321, 4.5.3.1.3).
	maxAddress = 254
)

// MayUse reports whether an address is one of addresses, which is how the
// configuration lists those an account may send from. An entry of "*",
// "@" and a domain allows every address in that domain, and itself, as
// RFC 8621 lets an identity say. Case does not matter.
func MayUse(addresses []string, email string) bool {
	for _, a := range addresses {
		if strings.EqualFold(a, email) {
			return true
		}
		if domain, ok := strings.CutPrefix(a, "*@"); ok {
			at := strings.LastIndexByte(email, '@')
			if at > 0 && strings.EqualFold(email[at+1:], domain) {
				return true
			}
		}
	}
	return false
}

// validEmail reports whether s looks like an address: a local part, "@"
// and a domain, without spaces, controls or angle brackets. The mail
// server checks the rest.
func validEmail(s string) bool {
	if len(s) > maxAddress {
		return false
	}
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f || r == '<' || r == '>' || unicode.IsControl(r) || r == utf8.RuneError {
			return false
		}
	}
	return true
}

// oneLine reports whether s holds no line breaks or other controls, as a
// name in a header field must not.
func oneLine(s string) bool {
	return !strings.ContainsFunc(s, unicode.IsControl)
}

func identityObject(id store.Identity) map[string]any {
	return map[string]any{
		"id":            id.ID,
		"name":          id.Name,
		"email":         id.Email,
		"replyTo":       addressesOrNull(id.ReplyTo),
		"bcc":           addressesOrNull(id.Bcc),
		"textSignature": id.TextSignature,
		"htmlSignature": id.HTMLSignature,
		"mayDelete":     !id.Configured,
	}
}

func addressesOrNull(list []store.EmailAddress) any {
	if list == nil {
		return nil
	}
	return list
}

// identityGet is Identity/get (RFC 8621, 6.1): the identities the
// configuration names, and those clients have made.
func identityGet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args getArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	props, err := properties(args.Properties, identityProperties, nil, "id")
	if err != nil {
		return nil, err
	}
	if args.IDs != nil && len(*args.IDs) > limits.MaxObjectsInGet {
		return nil, tooLarge
	}
	// The state is read first: a list newer than its state only makes a
	// client ask for changes it already has.
	state, err := src.Index.State(ctx, store.TypeIdentity)
	if err != nil {
		return nil, err
	}
	all, err := src.Index.Identities(ctx)
	if err != nil {
		return nil, err
	}
	list := []map[string]any{}
	notFound := []string{}
	if args.IDs == nil {
		for _, id := range all {
			list = append(list, pick(identityObject(id), props))
		}
	} else {
		for _, want := range *args.IDs {
			i := slices.IndexFunc(all, func(id store.Identity) bool { return id.ID == want })
			switch {
			case i >= 0 && !slices.ContainsFunc(list, func(o map[string]any) bool { return o["id"] == want }):
				list = append(list, pick(identityObject(all[i]), props))
			case i < 0 && !slices.Contains(notFound, want):
				notFound = append(notFound, want)
			}
		}
	}
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}

// identitySet is Identity/set (RFC 8621, 6.3). A client may make an
// identity for any address the configuration allows, change what it says,
// and destroy those it made; the configured ones stay.
func identitySet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args struct {
		AccountID string                                `json:"accountId"`
		IfInState *string                               `json:"ifInState"`
		Create    map[string]json.RawMessage            `json:"create"`
		Update    map[string]map[string]json.RawMessage `json:"update"`
		Destroy   []string                              `json:"destroy"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if src.Writer == nil {
		return nil, readOnly
	}
	if len(args.Create)+len(args.Update)+len(args.Destroy) > limits.MaxObjectsInSet {
		return nil, &jmap.MethodError{Type: "requestTooLarge"}
	}
	oldState, err := src.Index.State(ctx, store.TypeIdentity)
	if err != nil {
		return nil, err
	}
	if args.IfInState != nil && *args.IfInState != oldState {
		return nil, &jmap.MethodError{Type: "stateMismatch"}
	}

	created := map[string]any{}
	notCreated := map[string]*setError{}
	for _, cid := range slices.Sorted(maps.Keys(args.Create)) {
		id, serr := identityFromCreate(src, args.Create[cid])
		if serr != nil {
			notCreated[cid] = serr
			continue
		}
		newID, err := src.Index.AddIdentity(ctx, id)
		if errors.Is(err, store.ErrTooManyIdentities) {
			notCreated[cid] = &setError{Type: "overQuota", Description: "the account has as many identities as it may"}
			continue
		}
		if err != nil {
			return nil, err
		}
		created[cid] = map[string]any{"id": newID, "mayDelete": true}
		c.Created(cid, newID)
	}

	all, err := src.Index.Identities(ctx)
	if err != nil {
		return nil, err
	}
	find := func(raw string) (store.Identity, bool) {
		id, ok := c.ResolveID(raw)
		if !ok {
			return store.Identity{}, false
		}
		i := slices.IndexFunc(all, func(x store.Identity) bool { return x.ID == id })
		if i < 0 {
			return store.Identity{}, false
		}
		return all[i], true
	}

	updated := map[string]any{}
	notUpdated := map[string]*setError{}
	for _, raw := range slices.Sorted(maps.Keys(args.Update)) {
		id, ok := find(raw)
		if !ok {
			notUpdated[raw] = errNotFound
			continue
		}
		if serr := patchIdentity(&id, args.Update[raw]); serr != nil {
			notUpdated[raw] = serr
			continue
		}
		if err := src.Index.UpdateIdentity(ctx, id); errors.Is(err, store.ErrNoIdentity) {
			notUpdated[raw] = errNotFound
			continue
		} else if err != nil {
			return nil, err
		}
		updated[raw] = nil
	}

	destroyed := []string{}
	notDestroyed := map[string]*setError{}
	for _, raw := range args.Destroy {
		id, ok := find(raw)
		switch {
		case !ok:
			notDestroyed[raw] = errNotFound
			continue
		case id.Configured:
			notDestroyed[raw] = &setError{Type: "forbidden", Description: "the configuration names this identity; it goes when the configuration no longer does"}
			continue
		}
		if err := src.Index.RemoveIdentity(ctx, id.ID); errors.Is(err, store.ErrNoIdentity) {
			notDestroyed[raw] = errNotFound
			continue
		} else if err != nil {
			return nil, err
		}
		destroyed = append(destroyed, id.ID)
	}

	newState, err := src.Index.State(ctx, store.TypeIdentity)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accountId":    args.AccountID,
		"oldState":     oldState,
		"newState":     newState,
		"created":      nullIfEmpty(created),
		"updated":      nullIfEmpty(updated),
		"destroyed":    nullIfEmptyList(destroyed),
		"notCreated":   nullIfEmpty(notCreated),
		"notUpdated":   nullIfEmpty(notUpdated),
		"notDestroyed": nullIfEmpty(notDestroyed),
	}, nil
}

// identityFromCreate reads a new identity's properties.
func identityFromCreate(src *Source, raw json.RawMessage) (store.Identity, *setError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return store.Identity{}, &setError{Type: "invalidProperties", Description: "an Identity is an object"}
	}
	var id store.Identity
	emailRaw, ok := fields["email"]
	if !ok {
		return id, invalidProperty("email", "email is required")
	}
	if err := json.Unmarshal(emailRaw, &id.Email); err != nil || !validEmail(id.Email) {
		return id, invalidProperty("email", "email must be an address")
	}
	for _, prop := range slices.Sorted(maps.Keys(fields)) {
		switch prop {
		case "email":
		case "id", "mayDelete":
			return id, invalidProperty(prop, "%s is set by the server", prop)
		default:
			if serr := setIdentityProperty(&id, prop, fields[prop]); serr != nil {
				return id, serr
			}
		}
	}
	if !MayUse(src.Addresses, id.Email) {
		return id, &setError{Type: "forbiddenFrom", Description: "the configuration does not allow sending from this address"}
	}
	return id, nil
}

// patchIdentity applies an update to an identity.
func patchIdentity(id *store.Identity, patch map[string]json.RawMessage) *setError {
	for _, prop := range slices.Sorted(maps.Keys(patch)) {
		value := patch[prop]
		switch prop {
		case "id", "email", "mayDelete":
			current, _ := json.Marshal(identityObject(*id)[prop])
			if !jsonEqual(current, value) {
				return invalidProperty(prop, "%s cannot be changed", prop)
			}
		default:
			if strings.Contains(prop, "/") {
				return &setError{Type: "invalidPatch", Description: "an Identity has no properties to patch inside"}
			}
			if serr := setIdentityProperty(id, prop, value); serr != nil {
				return serr
			}
		}
	}
	return nil
}

// setIdentityProperty sets one of the properties a client may set.
func setIdentityProperty(id *store.Identity, prop string, raw json.RawMessage) *setError {
	str := func(max int, check func(string) bool) (string, *setError) {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", invalidProperty(prop, "%s must be a string", prop)
		}
		if len(s) > max {
			return "", invalidProperty(prop, "%s may be at most %d bytes", prop, max)
		}
		if check != nil && !check(s) {
			return "", invalidProperty(prop, "%s may not hold line breaks or other controls", prop)
		}
		return s, nil
	}
	var serr *setError
	switch prop {
	case "name":
		id.Name, serr = str(maxIdentityName, oneLine)
	case "textSignature":
		id.TextSignature, serr = str(maxSignature, nil)
	case "htmlSignature":
		id.HTMLSignature, serr = str(maxSignature, nil)
	case "replyTo":
		id.ReplyTo, serr = addressList(prop, raw)
	case "bcc":
		id.Bcc, serr = addressList(prop, raw)
	default:
		return invalidProperty(prop, "an Identity has no property %s", prop)
	}
	return serr
}

// addressList reads an EmailAddress[]|null.
func addressList(prop string, raw json.RawMessage) ([]store.EmailAddress, *setError) {
	if isNull(raw) {
		return nil, nil
	}
	var list []struct {
		Name  *string `json:"name"`
		Email *string `json:"email"`
	}
	if json.Unmarshal(raw, &list) != nil || list == nil {
		return nil, invalidProperty(prop, "%s must be a list of addresses or null", prop)
	}
	if len(list) > maxIdentityAddresses {
		return nil, invalidProperty(prop, "%s may hold at most %d addresses", prop, maxIdentityAddresses)
	}
	out := make([]store.EmailAddress, len(list))
	for i, a := range list {
		if a.Email == nil || !validEmail(*a.Email) {
			return nil, invalidProperty(prop, "%s holds something that is not an address", prop)
		}
		if a.Name != nil && (len(*a.Name) > maxIdentityName || !oneLine(*a.Name)) {
			return nil, invalidProperty(prop, "a name in %s may not hold line breaks or other controls", prop)
		}
		out[i] = store.EmailAddress{Name: a.Name, Email: *a.Email}
	}
	return out, nil
}

// jsonEqual reports whether two JSON values are the same value.
func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	ax, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return bytes.Equal(ax, by)
}
