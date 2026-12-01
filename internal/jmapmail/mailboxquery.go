package jmapmail

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

// mailboxQueryArgs are Mailbox/query's arguments (RFC 8621, 2.3), and with
// sinceQueryState and maxChanges those of Mailbox/queryChanges.
type mailboxQueryArgs struct {
	queryArgs
	SortAsTree   bool `json:"sortAsTree"`
	FilterAsTree bool `json:"filterAsTree"`

	SinceQueryState string `json:"sinceQueryState"`
	MaxChanges      *int   `json:"maxChanges"`
}

// mailboxQuery is Mailbox/query (RFC 8621, 2.3).
func mailboxQuery(ctx context.Context, c *jmap.Call) (any, error) {
	var args mailboxQueryArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if args.Limit != nil && *args.Limit < 0 {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "limit is negative"}
	}
	ids, state, err := queryMailboxes(ctx, src, args)
	if err != nil {
		return nil, err
	}
	total := len(ids)
	start := args.Position
	if args.Anchor != nil {
		i := slices.Index(ids, *args.Anchor)
		if i < 0 {
			return nil, &jmap.MethodError{Type: "anchorNotFound"}
		}
		start = i + args.AnchorOffset
	} else if start < 0 {
		start += total
	}
	start = max(0, min(start, total))
	end := total
	if args.Limit != nil {
		end = min(total, start+*args.Limit)
	}
	out := map[string]any{
		"accountId": args.AccountID, "queryState": state, "canCalculateChanges": true,
		"position": start, "ids": ids[start:end],
	}
	if args.CalculateTotal {
		out["total"] = total
	}
	return out, nil
}

// mailboxQueryChanges is Mailbox/queryChanges (RFC 8620, 5.6), worked out
// from the change log as Email/queryChanges is: every mailbox that changed
// is removed, and those of them in the results now added at their place.
func mailboxQueryChanges(ctx context.Context, c *jmap.Call) (any, error) {
	var args mailboxQueryArgs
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
	ids, state, err := queryMailboxes(ctx, src, args)
	if err != nil {
		return nil, err
	}
	ch, err := allChanges(ctx, src.Index, store.TypeMailbox, args.SinceQueryState)
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for _, list := range [][]string{ch.Created, ch.Updated, ch.Destroyed} {
		for _, id := range list {
			changed[id] = true
		}
	}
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
	if args.MaxChanges != nil && len(removed)+len(added) > *args.MaxChanges {
		return nil, &jmap.MethodError{Type: "tooManyChanges"}
	}
	out := map[string]any{
		"accountId": args.AccountID, "oldQueryState": args.SinceQueryState, "newQueryState": state,
		"removed": removed, "added": added,
	}
	if args.CalculateTotal {
		out["total"] = len(ids)
	}
	return out, nil
}

// queryMailboxes returns the ids of the mailboxes a query matches, in its
// order, and the mailbox state.
func queryMailboxes(ctx context.Context, src *Source, args mailboxQueryArgs) ([]string, string, error) {
	match, err := mailboxFilter(args.Filter, 0)
	if err != nil {
		return nil, "", err
	}
	type sortKey struct {
		less func(a, b map[string]any) bool
		asc  bool
	}
	var keys []sortKey
	for _, s := range args.Sort {
		var less func(a, b map[string]any) bool
		switch s.Property {
		case "name":
			less = func(a, b map[string]any) bool { return a["name"].(string) < b["name"].(string) }
		case "sortOrder":
			less = func(a, b map[string]any) bool { return a["sortOrder"].(int) < b["sortOrder"].(int) }
		default:
			return nil, "", &jmap.MethodError{Type: "unsupportedSort", Description: "mailboxes sort by sortOrder or name"}
		}
		keys = append(keys, sortKey{less, s.IsAscending == nil || *s.IsAscending})
	}
	if len(keys) == 0 {
		// The order clients show: by sortOrder, then by name.
		keys = []sortKey{
			{func(a, b map[string]any) bool { return a["sortOrder"].(int) < b["sortOrder"].(int) }, true},
			{func(a, b map[string]any) bool { return a["name"].(string) < b["name"].(string) }, true},
		}
	}
	before := func(a, b map[string]any) bool {
		for _, k := range keys {
			if k.less(a, b) {
				return k.asc
			}
			if k.less(b, a) {
				return !k.asc
			}
		}
		return a["id"].(string) < b["id"].(string)
	}

	boxes, counts, state, err := src.Index.MailboxCounts(ctx)
	if err != nil {
		return nil, "", err
	}
	objects := mailboxObjects(boxes, counts, src.Writer != nil, src.Sender != nil)
	all := make([]map[string]any, 0, len(objects))
	for _, o := range objects {
		all = append(all, o)
	}
	parentOf := func(o map[string]any) string {
		p, _ := o["parentId"].(string)
		return p
	}
	matched := func(o map[string]any) bool {
		if !match(o) {
			return false
		}
		if args.FilterAsTree {
			// A mailbox whose parent is left out is left out too.
			for p := parentOf(o); p != ""; {
				parent, ok := objects[p]
				if !ok || !match(parent) {
					return false
				}
				p = parentOf(parent)
			}
		}
		return true
	}

	var out []string
	if args.SortAsTree {
		// Each mailbox comes straight after its parent, siblings in the
		// order asked for.
		children := map[string][]map[string]any{}
		for _, o := range all {
			children[parentOf(o)] = append(children[parentOf(o)], o)
		}
		var walk func(parent string)
		walk = func(parent string) {
			kids := children[parent]
			sort.SliceStable(kids, func(i, j int) bool { return before(kids[i], kids[j]) })
			for _, o := range kids {
				if matched(o) {
					out = append(out, o["id"].(string))
				}
				walk(o["id"].(string))
			}
		}
		walk("")
	} else {
		sort.SliceStable(all, func(i, j int) bool { return before(all[i], all[j]) })
		for _, o := range all {
			if matched(o) {
				out = append(out, o["id"].(string))
			}
		}
	}
	if out == nil {
		out = []string{}
	}
	return out, state, nil
}

// mailboxFilter reads a Mailbox/query filter: parentId, name (contained in
// the name, without regard to case), role, hasAnyRole and isSubscribed,
// joined by AND, OR and NOT.
func mailboxFilter(raw json.RawMessage, depth int) (func(map[string]any) bool, error) {
	if len(raw) == 0 || isNull(raw) {
		return func(map[string]any) bool { return true }, nil
	}
	if depth > 10 {
		return nil, unsupportedFilter("the filter is nested too deeply")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "a filter is an object"}
	}
	if op, ok := fields["operator"]; ok {
		var operator string
		var conditions []json.RawMessage
		if json.Unmarshal(op, &operator) != nil || json.Unmarshal(fields["conditions"], &conditions) != nil {
			return nil, &jmap.MethodError{Type: "invalidArguments", Description: "a filter operator needs operator and conditions"}
		}
		var parts []func(map[string]any) bool
		for _, cond := range conditions {
			m, err := mailboxFilter(cond, depth+1)
			if err != nil {
				return nil, err
			}
			parts = append(parts, m)
		}
		some := func(o map[string]any) bool {
			return slices.ContainsFunc(parts, func(p func(map[string]any) bool) bool { return p(o) })
		}
		switch operator {
		case "AND":
			return func(o map[string]any) bool {
				return !slices.ContainsFunc(parts, func(p func(map[string]any) bool) bool { return !p(o) })
			}, nil
		case "OR":
			return some, nil
		case "NOT":
			return func(o map[string]any) bool { return !some(o) }, nil
		}
		return nil, unsupportedFilter("operator " + operator)
	}
	bad := func(name, what string) error {
		return &jmap.MethodError{Type: "invalidArguments", Description: name + " is " + what}
	}
	var tests []func(map[string]any) bool
	for name, value := range fields {
		switch name {
		case "parentId", "role":
			var want *string
			if json.Unmarshal(value, &want) != nil {
				return nil, bad(name, "a string or null")
			}
			tests = append(tests, func(o map[string]any) bool {
				got, _ := o[name].(string)
				if want == nil {
					return o[name] == nil
				}
				return got == *want
			})
		case "name":
			var want string
			if json.Unmarshal(value, &want) != nil {
				return nil, bad(name, "a string")
			}
			tests = append(tests, func(o map[string]any) bool {
				return strings.Contains(strings.ToLower(o["name"].(string)), strings.ToLower(want))
			})
		case "hasAnyRole", "isSubscribed":
			var want bool
			if json.Unmarshal(value, &want) != nil {
				return nil, bad(name, "true or false")
			}
			tests = append(tests, func(o map[string]any) bool {
				if name == "hasAnyRole" {
					return (o["role"] != nil) == want
				}
				return o["isSubscribed"] == want
			})
		default:
			return nil, unsupportedFilter("no condition " + name)
		}
	}
	return func(o map[string]any) bool {
		return !slices.ContainsFunc(tests, func(t func(map[string]any) bool) bool { return !t(o) })
	}, nil
}

// blobCopy is Blob/copy (RFC 8620, 6.3). It copies between accounts, which
// must differ, so with one account per user it is refused.
func blobCopy(_ context.Context, c *jmap.Call) (any, error) {
	var args struct {
		FromAccountID string `json:"fromAccountId"`
		AccountID     string `json:"accountId"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	if _, ok := c.User.Account(args.FromAccountID); !ok {
		return nil, &jmap.MethodError{Type: "fromAccountNotFound"}
	}
	if _, _, err := account(c, args.AccountID); err != nil {
		return nil, err
	}
	return nil, &jmap.MethodError{Type: "invalidArguments", Description: "fromAccountId and accountId are the same account; a blob needs no copying within one"}
}
