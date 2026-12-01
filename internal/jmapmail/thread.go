package jmapmail

import (
	"context"
	"slices"

	"github.com/gureetk/kittiwake/internal/jmap"
)

func threadGet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args getArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if args.IDs == nil || len(*args.IDs) > limits.MaxObjectsInGet {
		return nil, tooLarge
	}
	threads, state, err := src.Index.Threads(ctx, *args.IDs)
	if err != nil {
		return nil, err
	}
	list := []map[string]any{}
	notFound := []string{}
	for _, id := range *args.IDs {
		emails, ok := threads[id]
		switch {
		case ok && !slices.ContainsFunc(list, func(t map[string]any) bool { return t["id"] == id }):
			list = append(list, map[string]any{"id": id, "emailIds": emails})
		case !ok && !slices.Contains(notFound, id):
			notFound = append(notFound, id)
		}
	}
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}

var identityProperties = []string{"id", "name", "email", "replyTo", "bcc", "textSignature", "htmlSignature", "mayDelete"}

// identityGet serves the account's one identity: its own address, which is
// the one address the mail server will send as. Sending comes in a later
// version; the identity lets a client show who the account is.
func identityGet(_ context.Context, c *jmap.Call) (any, error) {
	var args getArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	a, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	props, err := properties(args.Properties, identityProperties, nil, "id")
	if err != nil {
		return nil, err
	}
	id := "i" + a.ID()
	identity := map[string]any{
		"id":            id,
		"name":          src.Name,
		"email":         src.Email,
		"replyTo":       nil,
		"bcc":           nil,
		"textSignature": "",
		"htmlSignature": "",
		"mayDelete":     false,
	}
	list := []map[string]any{}
	notFound := []string{}
	if args.IDs == nil || slices.Contains(*args.IDs, id) {
		list = append(list, pick(identity, props))
	}
	if args.IDs != nil {
		for _, other := range *args.IDs {
			if other != id && !slices.Contains(notFound, other) {
				notFound = append(notFound, other)
			}
		}
	}
	// One identity that never changes: its state never does either.
	return map[string]any{"accountId": args.AccountID, "state": "i0", "list": list, "notFound": notFound}, nil
}
