package jmapmail

import (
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
