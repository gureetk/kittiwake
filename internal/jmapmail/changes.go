package jmapmail

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

type changesArgs struct {
	AccountID  string `json:"accountId"`
	SinceState string `json:"sinceState"`
	MaxChanges *int   `json:"maxChanges"`
}

var cannotCalculate = &jmap.MethodError{Type: "cannotCalculateChanges"}

// changes serves Foo/changes (RFC 8620, 5.2) for a type of object.
func changes(typ store.Type, mailbox bool) jmap.MethodFunc {
	return func(ctx context.Context, c *jmap.Call) (any, error) {
		var args changesArgs
		if err := c.Decode(&args); err != nil {
			return nil, err
		}
		_, src, err := account(c, args.AccountID)
		if err != nil {
			return nil, err
		}
		max := 0
		if args.MaxChanges != nil {
			if *args.MaxChanges <= 0 {
				return nil, &jmap.MethodError{Type: "invalidArguments", Description: "maxChanges must be above zero"}
			}
			max = *args.MaxChanges
		}
		ch, err := src.Index.Changes(ctx, typ, args.SinceState, max)
		if errors.Is(err, store.ErrCannotCalculate) {
			return nil, cannotCalculate
		}
		if err != nil {
			return nil, err
		}
		out := map[string]any{
			"accountId":      args.AccountID,
			"oldState":       ch.OldState,
			"newState":       ch.NewState,
			"hasMoreChanges": ch.HasMore,
			"created":        ch.Created,
			"updated":        ch.Updated,
			"destroyed":      ch.Destroyed,
		}
		if mailbox {
			// Which properties changed is not tracked, so every change counts
			// as a change to all of them.
			out["updatedProperties"] = nil
		}
		return out, nil
	}
}

type queryChangesArgs struct {
	AccountID       string          `json:"accountId"`
	Filter          json.RawMessage `json:"filter"`
	Sort            []sortArg       `json:"sort"`
	SinceQueryState string          `json:"sinceQueryState"`
	MaxChanges      *int            `json:"maxChanges"`
	UpToID          *string         `json:"upToId"`
	CalculateTotal  bool            `json:"calculateTotal"`
	CollapseThreads bool            `json:"collapseThreads"`
}

// emailQueryChanges serves Email/queryChanges (RFC 8620, 5.6).
//
// The index does not keep old query results, so the answer is worked out
// from the change log: every message that changed in any way since the old
// state is reported as removed, and those of them in the results now as
// added, at their place. RFC 8620 allows this, since a client applies the
// removals before the additions and ends up with the right list.
//
// With threads collapsed, a change to one message can change which message
// stands for its thread, and with a condition on the keywords of a thread,
// whether the other messages of the thread match. For those queries every
// message of a changed thread, and of the thread of a changed message, is
// treated as changed. Other queries leave them out, so as not to use up
// maxChanges for nothing.
func emailQueryChanges(ctx context.Context, c *jmap.Call) (any, error) {
	var args queryChangesArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if args.MaxChanges != nil && *args.MaxChanges <= 0 {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "maxChanges must be above zero"}
	}
	q, err := buildQuery(ctx, src, args.Filter, args.Sort, args.CollapseThreads)
	if err != nil {
		return nil, err
	}

	// The query comes first and the changes after it. A change that lands
	// in between is then reported now and again next time, which is
	// harmless, where the other way round it could be missed.
	ids, state, err := src.Index.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	emailChanges, err := allChanges(ctx, src.Index, store.TypeEmail, args.SinceQueryState)
	if err != nil {
		return nil, err
	}

	changed := map[string]bool{}
	for _, list := range [][]string{emailChanges.Created, emailChanges.Updated, emailChanges.Destroyed} {
		for _, id := range list {
			changed[id] = true
		}
	}
	if args.CollapseThreads || threadCondition(q.Filter) {
		// A message created or destroyed changed its thread in the log; one
		// read, flagged or moved did not, and its thread is looked up.
		threadChanges, err := allChanges(ctx, src.Index, store.TypeThread, args.SinceQueryState)
		if err != nil {
			return nil, err
		}
		of, err := src.Index.ThreadsOf(ctx, emailChanges.Updated)
		if err != nil {
			return nil, err
		}
		members, _, err := src.Index.Threads(ctx, slices.Concat(threadChanges.Created, threadChanges.Updated, of))
		if err != nil {
			return nil, err
		}
		for _, list := range members {
			for _, id := range list {
				changed[id] = true
			}
		}
		// A thread's messages before the change may have moved to another
		// thread or gone; those are among the changed messages already.
	}
	return queryChangesAnswer(args.AccountID, args.SinceQueryState, state, ids, changed, args.MaxChanges, args.CalculateTotal)
}

// threadCondition reports whether a filter has, at any depth, a condition
// on the keywords of a message's thread.
func threadCondition(f store.Filter) bool {
	switch f := f.(type) {
	case store.Condition:
		return f.AllInThreadHaveKeyword != "" || f.SomeInThreadHaveKeyword != "" || f.NoneInThreadHaveKeyword != ""
	case store.Operator:
		return slices.ContainsFunc(f.Conditions, threadCondition)
	}
	return false
}

// queryChangesAnswer is the answer to Foo/queryChanges (RFC 8620, 5.6)
// for a query whose results are ids now, at state, when the objects in
// changed are all that may have changed since the state since. Each of
// them is removed, and those in the results now added at their place.
func queryChangesAnswer(accountID, since, state string, ids []string, changed map[string]bool, maxChanges *int, total bool) (map[string]any, error) {
	removed := []string{}
	for id := range changed {
		removed = append(removed, id)
	}
	slices.Sort(removed)
	added := []map[string]any{}
	for i, id := range ids {
		if changed[id] {
			added = append(added, map[string]any{"id": id, "index": i})
		}
	}
	if maxChanges != nil && len(removed)+len(added) > *maxChanges {
		return nil, &jmap.MethodError{Type: "tooManyChanges"}
	}
	out := map[string]any{
		"accountId":     accountID,
		"oldQueryState": since,
		"newQueryState": state,
		"removed":       removed,
		"added":         added,
	}
	if total {
		out["total"] = len(ids)
	}
	return out, nil
}

// allChanges reads every change of a type since a state, page by page.
func allChanges(ctx context.Context, idx *store.Account, typ store.Type, since string) (*store.Changes, error) {
	all := &store.Changes{OldState: since}
	for state := since; ; {
		ch, err := idx.Changes(ctx, typ, state, 0)
		if errors.Is(err, store.ErrCannotCalculate) {
			return nil, &jmap.MethodError{Type: "cannotCalculateChanges"}
		}
		if err != nil {
			return nil, err
		}
		all.Created = append(all.Created, ch.Created...)
		all.Updated = append(all.Updated, ch.Updated...)
		all.Destroyed = append(all.Destroyed, ch.Destroyed...)
		all.NewState = ch.NewState
		if !ch.HasMore {
			return all, nil
		}
		state = ch.NewState
	}
}
