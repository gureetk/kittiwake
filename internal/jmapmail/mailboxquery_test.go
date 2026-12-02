package jmapmail

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/emersion/go-imap/v2"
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

// A client that follows Mailbox/query with Mailbox/queryChanges has the
// list a fresh query gives after every change, also when the query treats
// the mailboxes as a tree, where a change to one moves or drops the
// mailboxes under it, and when a folder that comes or goes above a mailbox
// changes its name and parent.
func TestMailboxQueryChangesFollowedByAClient(t *testing.T) {
	for seed := range uint64(3) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { followMailboxQueryChanges(t, seed) })
	}
}

func followMailboxQueryChanges(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 1))
	f := newWritableFixture(t)
	byName := []map[string]any{{"property": "name", "isAscending": false}}
	subscribed := map[string]any{"isSubscribed": true}
	queries := []map[string]any{
		{},
		{"filter": subscribed, "filterAsTree": true},
		{"sortAsTree": true},
		{"sortAsTree": true, "sort": byName},
		{"filter": subscribed, "filterAsTree": true, "sortAsTree": true, "sort": byName},
		{"filter": map[string]any{"hasAnyRole": false}, "filterAsTree": true},
	}
	// A folder named Trash has that role while no folder says it has it.
	// When it loses it, it moves among the others, and the mailbox under it
	// with it.
	out := f.mailboxSet(map[string]any{"create": map[string]any{
		"a": map[string]any{"name": "Trash"},
		"o": map[string]any{"name": "Old", "parentId": "#a"},
	}})
	trash, _ := out["created"].(map[string]any)["a"].(map[string]any)["id"].(string)
	old, _ := out["created"].(map[string]any)["o"].(map[string]any)["id"].(string)
	if old == "" || f.mailboxObject(trash)["role"] != "trash" {
		t.Fatalf("the folder named Trash: %v", out)
	}
	boxes := []string{f.mailbox("INBOX"), f.mailbox("Sent"), f.mailbox("Projects/Garden"), trash, old}
	type client struct {
		list  []string
		state string
	}
	clients := make([]client, len(queries))
	for i, q := range queries {
		_, out := f.call("Mailbox/query", clone(q))
		clients[i] = client{strs(out["ids"]), out["queryState"].(string)}
	}

	made := map[string]bool{}   // the mailboxes the test made
	parents := map[string]int{} // how many mailboxes each holds
	parentOf := map[string]string{}
	for round := range 30 {
		switch round {
		case 8:
			// Another client makes a folder above Projects/Garden, which
			// becomes its parent, and its name Garden.
			f.imap.CreateFolder("Projects")
			f.sweep()
			boxes = append(boxes, f.mailbox("Projects"))
		case 15:
			// Another client makes a folder that says it is the trash.
			f.imap.CreateSpecialFolder("Bin", imap.MailboxAttrTrash)
			f.sweep()
			boxes = append(boxes, f.mailbox("Bin"))
		case 22:
			// The folder above goes, and what was under it hangs from
			// nothing.
			projects := f.mailbox("Projects")
			f.imap.HideFromList("Projects", true)
			f.sweep()
			boxes = slices.DeleteFunc(boxes, func(id string) bool { return id == projects })
		}
		switch op := rng.IntN(9); {
		case op < 3: // a new mailbox, often under another
			create := map[string]any{"name": fmt.Sprintf("Box %d", round), "isSubscribed": rng.IntN(2) == 0}
			parent := ""
			if rng.IntN(3) > 0 {
				parent = boxes[rng.IntN(len(boxes))]
				create["parentId"] = parent
			}
			out := f.mailboxSet(map[string]any{"create": map[string]any{"n": create}})
			obj, ok := out["created"].(map[string]any)["n"].(map[string]any)
			if !ok {
				t.Fatalf("round %d: not created: %v", round, out)
			}
			id := obj["id"].(string)
			boxes, made[id], parentOf[id] = append(boxes, id), true, parent
			parents[parent]++
		case op < 8: // subscribed or not
			id := boxes[rng.IntN(len(boxes))]
			now := f.mailboxObject(id)["isSubscribed"].(bool)
			f.mailboxSet(map[string]any{"update": map[string]any{id: map[string]any{"isSubscribed": !now}}})
		default: // a mailbox the test made, and that holds none, destroyed
			for i, id := range boxes {
				if made[id] && parents[id] == 0 {
					f.mailboxSet(map[string]any{"destroy": []string{id}})
					boxes = slices.Delete(boxes, i, i+1)
					parents[parentOf[id]]--
					break
				}
			}
		}

		for i, q := range queries {
			c := &clients[i]
			args := clone(q)
			args["sinceQueryState"], args["calculateTotal"] = c.state, true
			name, changes := f.call("Mailbox/queryChanges", args)
			if name != "Mailbox/queryChanges" {
				t.Fatalf("round %d, query %d: %s %v", round, i, name, changes)
			}
			_, fresh := f.call("Mailbox/query", clone(q))
			if got, want := applyQueryChanges(c.list, changes), strs(fresh["ids"]); !slices.Equal(got, want) {
				t.Fatalf("round %d, query %d: after the changes %v the client has\n%v\nand the server\n%v", round, i, changes, got, want)
			}
			if changes["total"] != float64(len(strs(fresh["ids"]))) {
				t.Fatalf("round %d, query %d: total %v, and the query finds %d", round, i, changes["total"], len(strs(fresh["ids"])))
			}
			c.list, c.state = strs(fresh["ids"]), changes["newQueryState"].(string)

			// From the new state, nothing.
			args["sinceQueryState"] = c.state
			if _, again := f.call("Mailbox/queryChanges", args); len(again["removed"].([]any))+len(again["added"].([]any)) != 0 {
				t.Fatalf("round %d, query %d: changes from the current state: %v", round, i, again)
			}
		}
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
