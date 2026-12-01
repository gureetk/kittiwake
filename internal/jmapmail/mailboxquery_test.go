package jmapmail

import (
	"slices"
	"testing"
)

func TestMailboxQuery(t *testing.T) {
	f := newWritableFixture(t)
	inbox, sent, parent := f.mailbox("INBOX"), f.mailbox("Sent"), f.mailbox("Projects/Garden")
	_, made := f.call("Mailbox/set", map[string]any{"create": map[string]any{"s": map[string]any{"name": "Seeds", "parentId": parent, "isSubscribed": false}}})
	child, _ := made["created"].(map[string]any)["s"].(map[string]any)["id"].(string)
	if child == "" {
		t.Fatalf("no child folder: %v", made)
	}
	_, out := f.call("Mailbox/get", map[string]any{"ids": nil, "properties": []string{"name"}})
	byName := map[string]bool{}
	for _, raw := range out["list"].([]any) {
		byName[raw.(map[string]any)["name"].(string)] = true
	}
	query := func(args map[string]any) []string {
		t.Helper()
		name, out := f.call("Mailbox/query", args)
		if name != "Mailbox/query" {
			t.Fatalf("answered %s: %v", name, out)
		}
		var ids []string
		for _, id := range out["ids"].([]any) {
			ids = append(ids, id.(string))
		}
		return ids
	}

	all := query(map[string]any{})
	if len(all) != len(byName) || all[0] != inbox || all[1] != sent {
		t.Errorf("all %v, want the inbox and Sent first", all)
	}
	for name, tc := range map[string]struct {
		filter map[string]any
		want   []string
	}{
		"role":       {map[string]any{"role": "inbox"}, []string{inbox}},
		"no role":    {map[string]any{"role": nil, "parentId": nil}, []string{parent}},
		"any role":   {map[string]any{"hasAnyRole": true}, []string{inbox, sent}},
		"parent":     {map[string]any{"parentId": parent}, []string{child}},
		"name":       {map[string]any{"name": "SEED"}, []string{child}},
		"subscribed": {map[string]any{"isSubscribed": true}, []string{inbox}},
		"not":        {map[string]any{"operator": "NOT", "conditions": []any{map[string]any{"hasAnyRole": true}}}, []string{parent, child}},
		"or":         {map[string]any{"operator": "OR", "conditions": []any{map[string]any{"role": "sent"}, map[string]any{"name": "garden"}}}, []string{sent, parent}},
	} {
		if got := query(map[string]any{"filter": tc.filter}); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if got := query(map[string]any{"filter": map[string]any{"name": "seeds"}, "filterAsTree": true}); len(got) != 0 {
		t.Errorf("as a tree, a mailbox whose parent does not match: %v", got)
	}
	tree := query(map[string]any{"sortAsTree": true, "sort": []map[string]any{{"property": "name", "isAscending": false}}})
	if i, j := slices.Index(tree, parent), slices.Index(tree, child); i < 0 || j != i+1 {
		t.Errorf("as a tree %v: the child should follow its parent", tree)
	}
	byNameDesc := query(map[string]any{"sort": []map[string]any{{"property": "name", "isAscending": false}}})
	if byNameDesc[0] != sent {
		t.Errorf("by name, descending: %v", byNameDesc)
	}
	_, out = f.call("Mailbox/query", map[string]any{"position": 1, "limit": 2, "calculateTotal": true})
	if out["position"] != float64(1) || len(out["ids"].([]any)) != 2 || out["total"] != float64(len(all)) || out["canCalculateChanges"] != true {
		t.Errorf("paging %v", out)
	}
	for args, want := range map[string]map[string]any{
		"unsupportedSort":   {"sort": []map[string]any{{"property": "totalEmails"}}},
		"unsupportedFilter": {"filter": map[string]any{"colour": "red"}},
		"anchorNotFound":    {"anchor": "m-nope"},
	} {
		if name, out := f.call("Mailbox/query", want); name != "error" || out["type"] != args {
			t.Errorf("%s: %s %v", args, name, out)
		}
	}

	// queryChanges: nothing since now; a new folder is removed and added
	// at its place.
	_, out = f.call("Mailbox/query", map[string]any{})
	state := out["queryState"].(string)
	_, out = f.call("Mailbox/queryChanges", map[string]any{"sinceQueryState": state})
	if asJSON(out["removed"]) != `[]` || asJSON(out["added"]) != `[]` || out["newQueryState"] != state {
		t.Errorf("no changes %v", out)
	}
	_, made = f.call("Mailbox/set", map[string]any{"create": map[string]any{"n": map[string]any{"name": "Archive 2026"}}})
	id := made["created"].(map[string]any)["n"].(map[string]any)["id"].(string)
	_, out = f.call("Mailbox/queryChanges", map[string]any{"sinceQueryState": state, "filter": map[string]any{"hasAnyRole": false}})
	removed := out["removed"].([]any)
	added := out["added"].([]any)
	if !slices.Contains(removed, any(id)) || len(added) != 1 || added[0].(map[string]any)["id"] != id {
		t.Errorf("after a new folder %v", out)
	}
	if name, out := f.call("Mailbox/queryChanges", map[string]any{"sinceQueryState": "nonsense"}); name != "error" || out["type"] != "cannotCalculateChanges" {
		t.Errorf("a bad state: %s %v", name, out)
	}
}

func TestBlobCopy(t *testing.T) {
	f := newFixture(t)
	if name, out := f.call("Blob/copy", map[string]any{"fromAccountId": f.acct, "blobIds": []string{"M1"}}); name != "error" || out["type"] != "invalidArguments" {
		t.Errorf("within one account: %s %v", name, out)
	}
	if name, out := f.call("Blob/copy", map[string]any{"fromAccountId": "a-nope", "blobIds": []string{"M1"}}); name != "error" || out["type"] != "fromAccountNotFound" {
		t.Errorf("from an unknown account: %s %v", name, out)
	}
}
