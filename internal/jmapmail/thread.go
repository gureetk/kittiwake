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
