package jmapmail

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

func strs(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

// applyQueryChanges does what a client does with Email/queryChanges:
// removals first, then additions at their places.
func applyQueryChanges(list []string, out map[string]any) []string {
	removed := strs(out["removed"])
	list = slices.DeleteFunc(slices.Clone(list), func(id string) bool { return slices.Contains(removed, id) })
	for _, a := range out["added"].([]any) {
		a := a.(map[string]any)
		i := int(a["index"].(float64))
		list = slices.Insert(list, min(i, len(list)), a["id"].(string))
	}
	return list
}

func TestQueryChanges(t *testing.T) {
	for _, collapse := range []bool{false, true} {
		t.Run(map[bool]string{false: "messages", true: "threads"}[collapse], func(t *testing.T) {
			f := newFixture(t)
			query := map[string]any{"sort": []map[string]any{{"property": "receivedAt", "isAscending": false}}, "collapseThreads": collapse}
			_, out := f.call("Email/query", clone(query))
			list, state := strs(out["ids"]), out["queryState"].(string)

			// Mail arrives, is read, moved, deleted, and a reply joins an
			// existing thread.
			day := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
			f.imap.DeliverAt("INBOX", "From: x@example.org\r\nSubject: new\r\nMessage-ID: <new@x>\r\n\r\nNew.\r\n", day)
			f.imap.DeliverAt("INBOX", "From: x@example.org\r\nSubject: Re: Newsletter\r\nMessage-ID: <re-news@x>\r\nIn-Reply-To: <news@example.org>\r\n\r\nRe.\r\n", day.Add(time.Hour))
			f.imap.SetFlags("INBOX", f.uids["attachment"], imap.FlagSeen)
			f.imap.Move("INBOX", "Sent", f.uids["related"])
			f.imap.Remove("INBOX", f.uids["plain"])
			f.sweep()

			q := clone(query)
			q["sinceQueryState"] = state
			name, changes := f.call("Email/queryChanges", q)
			if name != "Email/queryChanges" {
				t.Fatalf("%s %v", name, changes)
			}
			_, fresh := f.call("Email/query", clone(query))
			if got, want := applyQueryChanges(list, changes), strs(fresh["ids"]); !slices.Equal(got, want) {
				t.Errorf("after the changes the client has\n%v\nand the server\n%v", got, want)
			}
			if changes["newQueryState"] != fresh["queryState"] || changes["oldQueryState"] != state {
				t.Errorf("states %v %v, query state now %v", changes["oldQueryState"], changes["newQueryState"], fresh["queryState"])
			}

			// From the new state, nothing more.
			q["sinceQueryState"] = changes["newQueryState"]
			_, again := f.call("Email/queryChanges", q)
			if len(again["removed"].([]any))+len(again["added"].([]any)) != 0 {
				t.Errorf("changes from the current state: %v", again)
			}
		})
	}
}

// A client that keeps the result of a query and follows it with
// Email/queryChanges, applying removed and added as RFC 8620, 5.6 says,
// has the list a fresh query gives after every change: with threads
// collapsed, and with conditions on the keywords of a message's thread, at
// any depth of the filter, as well as without.
func TestQueryChangesFollowedByAClient(t *testing.T) {
	for seed := range uint64(3) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { followQueryChanges(t, seed) })
	}
}

func followQueryChanges(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 1))
	f := newFixture(t)
	newest := []map[string]any{{"property": "receivedAt", "isAscending": false}}
	inbox := f.mailbox("INBOX")
	queries := []map[string]any{
		{"sort": newest},
		{"sort": newest, "collapseThreads": true},
		{"sort": newest, "collapseThreads": true, "filter": map[string]any{"inMailbox": inbox}},
		{"sort": newest, "filter": map[string]any{"inMailbox": inbox, "someInThreadHaveKeyword": "$flagged"}},
		{"sort": newest, "filter": map[string]any{"operator": "NOT", "conditions": []any{map[string]any{"allInThreadHaveKeyword": "$seen"}}}},
		{"sort": newest, "filter": map[string]any{"operator": "OR", "conditions": []any{
			map[string]any{"inMailbox": f.mailbox("Sent")},
			map[string]any{"operator": "AND", "conditions": []any{map[string]any{"inMailbox": inbox}, map[string]any{"noneInThreadHaveKeyword": "$flagged"}}},
		}}},
	}
	type client struct {
		list  []string
		state string
	}
	clients := make([]client, len(queries))
	for i, q := range queries {
		_, out := f.call("Email/query", clone(q))
		clients[i] = client{strs(out["ids"]), out["queryState"].(string)}
	}

	// What the server holds, by folder, and the Message-IDs a new message
	// may reply to.
	folders := []string{"INBOX", "Sent", "Projects/Garden"}
	held := map[string][]uint32{
		"INBOX": {f.uids["plain"], f.uids["alternative"], f.uids["attachment"], f.uids["related"]},
		"Sent":  {f.uids["reply"]},
	}
	msgids := []string{"<plain@example.org>", "<news@example.org>", "<photos@example.org>", "<order@example.org>", "<reply@example.org>"}
	pick := func() (string, int, bool) {
		var where []string
		for _, folder := range folders {
			for range held[folder] {
				where = append(where, folder)
			}
		}
		if len(where) == 0 {
			return "", 0, false
		}
		folder := where[rng.IntN(len(where))]
		return folder, rng.IntN(len(held[folder])), true
	}
	day := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)

	for round := range 30 {
		for range 1 + rng.IntN(2) {
			switch op := rng.IntN(8); {
			case op < 2: // new mail, often a reply
				n := len(msgids) + 1
				msg := fmt.Sprintf("From: x@example.org\r\nSubject: m%d\r\nMessage-ID: <m%d@example.org>\r\n", n, n)
				if rng.IntN(3) > 0 {
					msg += "In-Reply-To: " + msgids[rng.IntN(len(msgids))] + "\r\n"
				}
				folder := folders[rng.IntN(len(folders))]
				held[folder] = append(held[folder], f.imap.DeliverAt(folder, msg+"\r\nText.\r\n", day.Add(time.Duration(n)*time.Hour)))
				msgids = append(msgids, fmt.Sprintf("<m%d@example.org>", n))
			case op < 5: // read, unread, flagged or not
				if folder, i, ok := pick(); ok {
					var flags []imap.Flag
					if rng.IntN(2) == 0 {
						flags = append(flags, imap.FlagSeen)
					}
					if rng.IntN(2) == 0 {
						flags = append(flags, imap.FlagFlagged)
					}
					f.imap.SetFlags(folder, held[folder][i], flags...)
				}
			case op < 7: // moved
				if from, i, ok := pick(); ok {
					to := folders[rng.IntN(len(folders))]
					if to == from {
						continue
					}
					uid := held[from][i]
					held[from] = slices.Delete(held[from], i, i+1)
					held[to] = append(held[to], f.imap.Move(from, to, uid)...)
				}
			default: // deleted
				if folder, i, ok := pick(); ok {
					f.imap.Remove(folder, held[folder][i])
					held[folder] = slices.Delete(held[folder], i, i+1)
				}
			}
		}
		f.sweep()

		for i, q := range queries {
			c := &clients[i]
			args := clone(q)
			args["sinceQueryState"], args["calculateTotal"] = c.state, true
			name, changes := f.call("Email/queryChanges", args)
			if name != "Email/queryChanges" {
				t.Fatalf("round %d, query %d: %s %v", round, i, name, changes)
			}
			_, fresh := f.call("Email/query", clone(q))
			if got, want := applyQueryChanges(c.list, changes), strs(fresh["ids"]); !slices.Equal(got, want) {
				t.Fatalf("round %d, query %d: after the changes %v the client has\n%v\nand the server\n%v", round, i, changes, got, want)
			}
			if changes["total"] != float64(len(strs(fresh["ids"]))) {
				t.Fatalf("round %d, query %d: total %v, and the query finds %d", round, i, changes["total"], len(strs(fresh["ids"])))
			}
			c.list, c.state = strs(fresh["ids"]), changes["newQueryState"].(string)

			// From the new state, nothing.
			args["sinceQueryState"] = c.state
			if _, again := f.call("Email/queryChanges", args); len(again["removed"].([]any))+len(again["added"].([]any)) != 0 {
				t.Fatalf("round %d, query %d: changes from the current state: %v", round, i, again)
			}
		}
	}
}

// Only a query that depends on the rest of a thread counts a thread's
// other messages as changed, so that the others do not use up maxChanges
// for nothing.
func TestQueryChangesCountTheThreadOnlyWhereItMatters(t *testing.T) {
	f := newFixture(t)
	query := map[string]any{"sort": []map[string]any{{"property": "receivedAt", "isAscending": false}}}
	_, out := f.call("Email/query", clone(query))
	state := out["queryState"].(string)

	// The reply in Sent shares its thread with the plain message.
	f.imap.SetFlags("Sent", f.uids["reply"], imap.FlagFlagged)
	f.sweep()

	for _, tc := range []struct {
		what  string
		extra map[string]any
		want  string // the error, if any
	}{
		{"messages", nil, ""},
		{"threads", map[string]any{"collapseThreads": true}, "tooManyChanges"},
		{"a thread condition", map[string]any{"filter": map[string]any{"someInThreadHaveKeyword": "$flagged"}}, "tooManyChanges"},
	} {
		args := clone(query)
		for k, v := range tc.extra {
			args[k] = v
		}
		args["sinceQueryState"], args["maxChanges"] = state, 2
		name, out := f.call("Email/queryChanges", args)
		if got := errorType(name, out); got != tc.want {
			t.Errorf("%s: %s %v, want %q", tc.what, name, out, tc.want)
		}
	}
}

func TestChanges(t *testing.T) {
	f := newFixture(t)
	_, out := f.call("Email/get", map[string]any{"ids": []string{f.id("plain")}, "properties": []string{"id"}})
	emailState := out["state"].(string)
	_, out = f.call("Mailbox/get", map[string]any{"ids": nil, "properties": []string{"id"}})
	boxState := out["state"].(string)

	f.imap.SetFlags("INBOX", f.uids["alternative"], imap.FlagFlagged)
	f.imap.Remove("INBOX", f.uids["related"])
	newUID := f.imap.Deliver("INBOX")
	f.sweep()

	_, ch := f.call("Email/changes", map[string]any{"sinceState": emailState})
	_, uids, _ := f.idx.Folder(t.Context(), "INBOX")
	want := map[string][]string{
		"created":   {uids[newUID].ID},
		"updated":   {f.id("alternative")},
		"destroyed": {},
	}
	related := ""
	for _, id := range strs(ch["destroyed"]) {
		related = id
	}
	if related == "" {
		t.Errorf("nothing destroyed: %v", ch)
	}
	for k, v := range want {
		if k == "destroyed" {
			continue
		}
		if got := strs(ch[k]); !slices.Equal(got, v) {
			t.Errorf("%s %v, want %v", k, got, v)
		}
	}
	if ch["hasMoreChanges"] != false || ch["oldState"] != emailState {
		t.Errorf("changes %v", ch)
	}

	// The inbox's counts changed, so the inbox did.
	_, mc := f.call("Mailbox/changes", map[string]any{"sinceState": boxState})
	if got := strs(mc["updated"]); !slices.Equal(got, []string{f.mailbox("INBOX")}) || mc["updatedProperties"] != nil {
		t.Errorf("mailbox changes %v", mc)
	}

	// Paging.
	_, page := f.call("Email/changes", map[string]any{"sinceState": emailState, "maxChanges": 1})
	if page["hasMoreChanges"] != true || len(strs(page["created"]))+len(strs(page["updated"]))+len(page["destroyed"].([]any)) != 1 {
		t.Errorf("a page of one: %v", page)
	}

	for _, bad := range []map[string]any{
		{"sinceState": "nonsense"},
		{"sinceState": "x.1"},
	} {
		if name, out := f.call("Email/changes", bad); errorType(name, out) != "cannotCalculateChanges" {
			t.Errorf("%v: %s %v", bad, name, out)
		}
	}
	if name, out := f.call("Email/changes", map[string]any{"sinceState": emailState, "maxChanges": 0}); errorType(name, out) != "invalidArguments" {
		t.Errorf("maxChanges 0: %s %v", name, out)
	}
	if name, out := f.call("Email/queryChanges", map[string]any{"sinceQueryState": emailState, "maxChanges": 1}); errorType(name, out) != "tooManyChanges" {
		t.Errorf("too many changes: %s %v", name, out)
	}
	if name, out := f.call("Thread/changes", map[string]any{"sinceState": "nonsense"}); errorType(name, out) != "cannotCalculateChanges" {
		t.Errorf("thread changes: %s %v", name, out)
	}
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
