package jmapmail

import (
	"context"
	"errors"
	"testing"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
)

func (f *fixture) quotaCall(name string, args map[string]any) (string, map[string]any) {
	f.t.Helper()
	if _, ok := args["accountId"]; !ok {
		args["accountId"] = f.acct
	}
	r := f.requestUsing([]string{jmap.CapCore, CapQuota}, []any{[]any{name, args, "q"}})
	return r[0][0].(string), r[0][1].(map[string]any)
}

func TestQuotas(t *testing.T) {
	f := newFixture(t)
	usage := int64(2048)
	f.src.Quotas = func(context.Context) ([]imapread.Quota, error) {
		return []imapread.Quota{
			{Root: "User quota", Resource: "STORAGE", Usage: usage, Limit: 10240},
			{Root: "User quota", Resource: "MESSAGE", Usage: 42, Limit: 1000},
			{Root: "User quota", Resource: "MAILBOX", Usage: 3, Limit: 100},
		}, nil
	}
	_, out := f.quotaCall("Quota/get", map[string]any{"ids": nil})
	list := out["list"].([]any)
	if len(list) != 2 {
		t.Fatalf("quotas %v", out)
	}
	storage, count := list[0].(map[string]any), list[1].(map[string]any)
	if storage["resourceType"] != "octets" || storage["used"] != float64(2048*1024) || storage["hardLimit"] != float64(10240*1024) ||
		storage["scope"] != "account" || storage["name"] != "User quota" || asJSON(storage["types"]) != `["Email"]` {
		t.Errorf("storage %v", storage)
	}
	if count["resourceType"] != "count" || count["used"] != float64(42) || count["id"] == storage["id"] {
		t.Errorf("count %v", count)
	}
	state := out["state"].(string)

	_, out = f.quotaCall("Quota/get", map[string]any{"ids": []string{count["id"].(string), "q-nope"}, "properties": []string{"used"}})
	if asJSON(out["list"]) != `[{"id":"`+count["id"].(string)+`","used":42}]` || asJSON(out["notFound"]) != `["q-nope"]` {
		t.Errorf("by id %v", out)
	}

	// The same quotas keep their ids and state; new usage moves the state,
	// and changes from the old one cannot be worked out.
	if name, out := f.quotaCall("Quota/changes", map[string]any{"sinceState": state}); name != "Quota/changes" || out["newState"] != state {
		t.Errorf("no change: %s %v", name, out)
	}
	usage = 4096
	_, out = f.quotaCall("Quota/get", map[string]any{"ids": nil})
	if out["state"] == state || out["list"].([]any)[0].(map[string]any)["id"] != storage["id"] {
		t.Errorf("after a change %v", out)
	}
	if name, out := f.quotaCall("Quota/changes", map[string]any{"sinceState": state}); name != "error" || out["type"] != "cannotCalculateChanges" {
		t.Errorf("from an old state: %s %v", name, out)
	}

	for filter, want := range map[string]string{
		`{"resourceType":"count"}`: `["` + count["id"].(string) + `"]`,
		`{"name":"user"}`:          `["` + storage["id"].(string) + `","` + count["id"].(string) + `"]`,
		`{"type":"Calendar"}`:      `[]`,
		`{"operator":"NOT","conditions":[{"scope":"account"}]}`: `[]`,
	} {
		var parsed any
		if err := jsonUnmarshal(filter, &parsed); err != nil {
			t.Fatal(err)
		}
		_, out := f.quotaCall("Quota/query", map[string]any{"filter": parsed})
		if asJSON(out["ids"]) != want {
			t.Errorf("query %s: %v", filter, out)
		}
	}
	_, out = f.quotaCall("Quota/query", map[string]any{"sort": []map[string]any{{"property": "used", "isAscending": false}}})
	if asJSON(out["ids"]) != `["`+storage["id"].(string)+`","`+count["id"].(string)+`"]` {
		t.Errorf("sorted by use %v", out)
	}
	if name, out := f.quotaCall("Quota/query", map[string]any{"sort": []map[string]any{{"property": "hardLimit"}}}); name != "error" || out["type"] != "unsupportedSort" {
		t.Errorf("an unknown sort: %s %v", name, out)
	}

	// A server without QUOTA has none; one that fails is unavailable.
	f.src.Quotas = func(context.Context) ([]imapread.Quota, error) { return nil, imapread.ErrNoQuota }
	if _, out := f.quotaCall("Quota/get", map[string]any{"ids": nil}); asJSON(out["list"]) != `[]` {
		t.Errorf("without QUOTA %v", out)
	}
	f.src.Quotas = func(context.Context) ([]imapread.Quota, error) { return nil, errors.New("connection lost") }
	if name, out := f.quotaCall("Quota/get", map[string]any{"ids": nil}); name != "error" || out["type"] != "serverUnavailable" {
		t.Errorf("a failing server: %s %v", name, out)
	}
}
