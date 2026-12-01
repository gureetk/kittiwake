package jmapmail

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
)

// CapQuota is the capability of quotas (RFC 9425).
const CapQuota = "urn:ietf:params:jmap:quota"

var quotaProperties = []string{"id", "resourceType", "used", "hardLimit", "scope", "name", "types",
	"warnLimit", "softLimit", "description"}

// quotas reads the mail server's quotas as JMAP Quota objects (RFC 9425,
// 4.1), and a state made from them. A server without the QUOTA extension
// has none. STORAGE, which IMAP counts in units of 1024 octets, becomes
// octets, and MESSAGE a count; other resources are left out.
func quotas(ctx context.Context, src *Source) ([]map[string]any, string, error) {
	var list []imapread.Quota
	if src.Quotas != nil {
		var err error
		list, err = src.Quotas(ctx)
		if errors.Is(err, imapread.ErrNoQuota) {
			list, err = nil, nil
		}
		if err != nil {
			return nil, "", err
		}
	}
	out := []map[string]any{}
	state := sha256.New()
	for _, q := range list {
		var kind string
		used, limit := q.Usage, q.Limit
		switch q.Resource {
		case "STORAGE":
			kind, used, limit = "octets", used*1024, limit*1024
		case "MESSAGE":
			kind = "count"
		default:
			continue
		}
		sum := sha256.Sum256([]byte(q.Root + "\x00" + q.Resource))
		name := q.Root
		if name == "" {
			name = "mailbox"
		}
		out = append(out, map[string]any{
			"id":           "q" + hex.EncodeToString(sum[:8]),
			"resourceType": kind,
			"used":         max(used, 0),
			"hardLimit":    max(limit, 0),
			"scope":        "account",
			"name":         name,
			"types":        []string{"Email"},
			"warnLimit":    nil,
			"softLimit":    nil,
			"description":  nil,
		})
		fmt.Fprintf(state, "%s\x00%s\x00%d\x00%d\x00", q.Root, q.Resource, q.Usage, q.Limit)
	}
	return out, "q" + hex.EncodeToString(state.Sum(nil)[:8]), nil
}

// quotaGet is Quota/get (RFC 9425, 4.2).
func quotaGet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args getArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	props, err := properties(args.Properties, quotaProperties, nil, "id")
	if err != nil {
		return nil, err
	}
	if args.IDs != nil && len(*args.IDs) > limits.MaxObjectsInGet {
		return nil, tooLarge
	}
	all, state, err := quotas(ctx, src)
	if err != nil {
		return nil, fromServer(err)
	}
	list := []map[string]any{}
	notFound := []string{}
	if args.IDs == nil {
		for _, q := range all {
			list = append(list, pick(q, props))
		}
	} else {
		for _, want := range *args.IDs {
			i := slices.IndexFunc(all, func(q map[string]any) bool { return q["id"] == want })
			switch {
			case i >= 0 && !slices.ContainsFunc(list, func(o map[string]any) bool { return o["id"] == want }):
				list = append(list, pick(all[i], props))
			case i < 0 && !slices.Contains(notFound, want):
				notFound = append(notFound, want)
			}
		}
	}
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}

// quotaChanges is Quota/changes (RFC 9425, 4.3). Nothing is kept of earlier
// quotas, so from any state but the current one the answer is
// cannotCalculateChanges, and the client reads them again.
func quotaChanges(ctx context.Context, c *jmap.Call) (any, error) {
	var args changesArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	_, state, err := quotas(ctx, src)
	if err != nil {
		return nil, fromServer(err)
	}
	if args.SinceState != state {
		return nil, cannotCalculate
	}
	return map[string]any{
		"accountId": args.AccountID, "oldState": state, "newState": state, "hasMoreChanges": false,
		"created": []string{}, "updated": []string{}, "destroyed": []string{},
	}, nil
}

// quotaQuery is Quota/query (RFC 9425, 4.4).
func quotaQuery(ctx context.Context, c *jmap.Call) (any, error) {
	var args queryArgs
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
	match, err := quotaFilter(args.Filter, 0)
	if err != nil {
		return nil, err
	}
	all, state, err := quotas(ctx, src)
	if err != nil {
		return nil, fromServer(err)
	}
	var found []map[string]any
	for _, q := range all {
		if match(q) {
			found = append(found, q)
		}
	}
	for i := len(args.Sort) - 1; i >= 0; i-- {
		s := args.Sort[i]
		asc := s.IsAscending == nil || *s.IsAscending
		var less func(a, b map[string]any) bool
		switch s.Property {
		case "name":
			less = func(a, b map[string]any) bool { return a["name"].(string) < b["name"].(string) }
		case "used":
			less = func(a, b map[string]any) bool { return a["used"].(int64) < b["used"].(int64) }
		default:
			return nil, &jmap.MethodError{Type: "unsupportedSort", Description: "quotas sort by name or used"}
		}
		sort.SliceStable(found, func(i, j int) bool {
			if asc {
				return less(found[i], found[j])
			}
			return less(found[j], found[i])
		})
	}
	ids := make([]string, len(found))
	for i, q := range found {
		ids[i] = q["id"].(string)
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
		"accountId": args.AccountID, "queryState": state, "canCalculateChanges": false,
		"position": start, "ids": ids[start:end],
	}
	if args.CalculateTotal {
		out["total"] = total
	}
	return out, nil
}

// quotaFilter reads a Quota/query filter: name (contained in the name),
// scope and resourceType (exactly), and type (one of the types), joined by
// AND, OR and NOT.
func quotaFilter(raw json.RawMessage, depth int) (func(map[string]any) bool, error) {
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
			m, err := quotaFilter(cond, depth+1)
			if err != nil {
				return nil, err
			}
			parts = append(parts, m)
		}
		some := func(q map[string]any) bool {
			return slices.ContainsFunc(parts, func(p func(map[string]any) bool) bool { return p(q) })
		}
		switch operator {
		case "AND":
			return func(q map[string]any) bool {
				return !slices.ContainsFunc(parts, func(p func(map[string]any) bool) bool { return !p(q) })
			}, nil
		case "OR":
			return some, nil
		case "NOT":
			return func(q map[string]any) bool { return !some(q) }, nil
		}
		return nil, unsupportedFilter("operator " + operator)
	}
	var tests []func(map[string]any) bool
	for name, value := range fields {
		var s string
		if json.Unmarshal(value, &s) != nil {
			return nil, &jmap.MethodError{Type: "invalidArguments", Description: name + " is a string"}
		}
		switch name {
		case "name":
			tests = append(tests, func(q map[string]any) bool {
				return strings.Contains(strings.ToLower(q["name"].(string)), strings.ToLower(s))
			})
		case "scope", "resourceType":
			tests = append(tests, func(q map[string]any) bool { return q[name] == s })
		case "type":
			tests = append(tests, func(q map[string]any) bool { return slices.Contains(q["types"].([]string), s) })
		default:
			return nil, unsupportedFilter("no condition " + name)
		}
	}
	return func(q map[string]any) bool {
		return !slices.ContainsFunc(tests, func(t func(map[string]any) bool) bool { return !t(q) })
	}, nil
}

// quotaQueryChanges answers that it cannot, as Quota/query says.
func quotaQueryChanges(_ context.Context, c *jmap.Call) (any, error) {
	var args struct {
		AccountID string `json:"accountId"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	if _, _, err := account(c, args.AccountID); err != nil {
		return nil, err
	}
	return nil, cannotCalculate
}
