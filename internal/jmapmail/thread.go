package jmapmail

import (
	"context"
	"maps"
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
	// A thread has these two properties alone, and both are always given.
	list, notFound := getList(args.IDs, []string{"id", "emailIds"}, slices.Collect(maps.Keys(threads)), func(id string) map[string]any {
		return map[string]any{"id": id, "emailIds": threads[id]}
	})
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}
