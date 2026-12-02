package jmapmail

import (
	"context"
	"slices"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/store"
)

func (f *fixture) mailboxSet(args map[string]any) map[string]any {
	f.t.Helper()
	name, out := f.call("Mailbox/set", args)
	if name != "Mailbox/set" {
		f.t.Fatalf("Mailbox/set answered %s: %v", name, out)
	}
	return out
}

// serverFolders returns the server's folders and whether each is
// subscribed.
func (f *fixture) serverFolders() map[string]bool {
	f.t.Helper()
	list, err := f.reader.Folders(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]bool{}
	for _, fo := range list {
		out[fo.Name] = fo.Subscribed
	}
	return out
}

func (f *fixture) mailboxObject(id string) map[string]any {
	f.t.Helper()
	_, out := f.call("Mailbox/get", map[string]any{"ids": []string{id}})
	list := out["list"].([]any)
	if len(list) != 1 {
		f.t.Fatalf("no mailbox %s: %v", id, out)
	}
	return list[0].(map[string]any)
}

func createdID(t *testing.T, out map[string]any, cid string) string {
	t.Helper()
	all, _ := out["created"].(map[string]any)
	c, _ := all[cid].(map[string]any)
	if c == nil {
		t.Fatalf("%s not created: %v", cid, out)
	}
	return c["id"].(string)
}

func TestMailboxSet(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus, imap.CapMove)
	before := f.mailboxState()

	// A child before its parent: the creation id is resolved once the
	// parent exists.
	out := f.mailboxSet(map[string]any{"create": map[string]any{
		"a-child":  map[string]any{"name": "2026", "parentId": "#b-parent"},
		"b-parent": map[string]any{"name": "Receipts", "isSubscribed": true},
	}})
	parent, child := createdID(t, out, "b-parent"), createdID(t, out, "a-child")
	if out["oldState"] != before || out["newState"] == before {
		t.Errorf("states %v", out)
	}
	if folders := f.serverFolders(); !folders["Receipts"] || !hasFolder(folders, "Receipts/2026") || folders["Receipts/2026"] {
		t.Errorf("on the server: %v", folders)
	}
	if got := f.mailboxObject(child); got["name"] != "2026" || got["parentId"] != parent || got["isSubscribed"] != false {
		t.Errorf("the child: %v", got)
	}
	if got := f.mailboxObject(parent); got["isSubscribed"] != true || got["myRights"].(map[string]any)["mayDelete"] != true {
		t.Errorf("the parent: %v", got)
	}

	// A message in the child keeps its mailbox through the parent's
	// rename, and the folders keep their ids.
	msg := f.id("plain")
	f.set(map[string]any{"update": map[string]any{msg: map[string]any{"mailboxIds": map[string]bool{child: true}}}})
	out = f.mailboxSet(map[string]any{"update": map[string]any{parent: map[string]any{"name": "Bills", "isSubscribed": false}}})
	if asJSON(out["updated"]) != `{"`+parent+`":null}` {
		t.Fatalf("rename: %v", out)
	}
	if folders := f.serverFolders(); !hasFolder(folders, "Bills/2026") || hasFolder(folders, "Receipts") || folders["Bills"] {
		t.Errorf("on the server after renaming: %v", folders)
	}
	if got := f.mailboxObject(child); got["parentId"] != parent || got["name"] != "2026" {
		t.Errorf("the child after renaming its parent: %v", got)
	}
	if got := f.get(msg, map[string]any{"properties": []string{"mailboxIds"}}); asJSON(got["mailboxIds"]) != `{"`+child+`":true}` {
		t.Errorf("the message after the rename: %v", got)
	}
	state, email := f.mailboxState(), f.emailState()
	f.sweep()
	if f.mailboxState() != state || f.emailState() != email {
		t.Error("the sync after renaming changed something")
	}

	// Moving the child to the top.
	out = f.mailboxSet(map[string]any{"update": map[string]any{child: map[string]any{"parentId": nil, "name": "Receipts 2026"}}})
	if asJSON(out["updated"]) != `{"`+child+`":null}` {
		t.Fatalf("move: %v", out)
	}
	if folders := f.serverFolders(); !hasFolder(folders, "Receipts 2026") || hasFolder(folders, "Bills/2026") {
		t.Errorf("on the server after moving: %v", folders)
	}
	if got := f.mailboxObject(child); got["parentId"] != nil {
		t.Errorf("after moving to the top: %v", got)
	}

	// Destroying: not while it holds mail, unless asked.
	out = f.mailboxSet(map[string]any{"destroy": []string{child}})
	if setErr(out, "notDestroyed", child)["type"] != "mailboxHasEmail" {
		t.Errorf("destroying a mailbox with mail: %v", out)
	}
	email = f.emailState()
	out = f.mailboxSet(map[string]any{"destroy": []string{child, parent}, "onDestroyRemoveEmails": true})
	if len(out["destroyed"].([]any)) != 2 {
		t.Fatalf("destroy: %v", out)
	}
	if folders := f.serverFolders(); hasFolder(folders, "Receipts 2026") || hasFolder(folders, "Bills") {
		t.Errorf("on the server after destroying: %v", folders)
	}
	_, changes := f.call("Email/changes", map[string]any{"sinceState": email})
	if asJSON(changes["destroyed"]) != `["`+msg+`"]` {
		t.Errorf("the message in the destroyed mailbox: %v", changes)
	}
}

func hasFolder(folders map[string]bool, name string) bool {
	_, ok := folders[name]
	return ok
}

func (f *fixture) mailboxState() string {
	f.t.Helper()
	_, out := f.call("Mailbox/get", map[string]any{"ids": []string{}})
	return out["state"].(string)
}

// A mailbox holding another cannot go first.
func TestMailboxSetHasChild(t *testing.T) {
	f := newWritableFixture(t)
	out := f.mailboxSet(map[string]any{"create": map[string]any{
		"p": map[string]any{"name": "Top"}, "q": map[string]any{"name": "Below", "parentId": "#p"}}})
	parent := createdID(t, out, "p")
	out = f.mailboxSet(map[string]any{"destroy": []string{parent}})
	if setErr(out, "notDestroyed", parent)["type"] != "mailboxHasChild" {
		t.Errorf("destroying a parent: %v", out)
	}
}

// The index can be behind the mail server, and deleting a folder deletes
// what is in it. A mailbox that looks empty is therefore only destroyed if
// the server agrees that it is.
func TestMailboxSetDestroyAsksTheServer(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	f.imap.CreateFolder("Late")
	f.imap.CreateFolder("Binned")
	binned := f.imap.Deliver("Binned")
	f.imap.SetFlags("Binned", binned, imap.FlagDeleted)
	f.sweep()
	late, bin := f.mailbox("Late"), f.mailbox("Binned")

	// Mail arrives that the index has not seen.
	f.imap.Deliver("Late")
	if got := f.mailboxObject(late); got["totalEmails"] != float64(0) {
		t.Fatalf("the index already has the message: %v", got)
	}
	out := f.mailboxSet(map[string]any{"destroy": []string{late}})
	if setErr(out, "notDestroyed", late)["type"] != "mailboxHasEmail" {
		t.Fatalf("destroying a mailbox with mail the index has not seen: %v", out)
	}
	if !hasFolder(f.serverFolders(), "Late") {
		t.Fatal("the folder was deleted, and the message in it")
	}
	if !slices.Contains(f.changedFolders(), "Late") {
		t.Errorf("no sync of the folder was asked for: %v", f.changedFolders())
	}

	// With the client's say-so it goes, mail and all.
	out = f.mailboxSet(map[string]any{"destroy": []string{late}, "onDestroyRemoveEmails": true})
	if asJSON(out["destroyed"]) != `["`+late+`"]` || hasFolder(f.serverFolders(), "Late") {
		t.Errorf("destroying it with its mail: %v", out)
	}

	// A message marked deleted is in no client's list, and does not keep
	// its folder.
	out = f.mailboxSet(map[string]any{"destroy": []string{bin}})
	if asJSON(out["destroyed"]) != `["`+bin+`"]` || hasFolder(f.serverFolders(), "Binned") {
		t.Errorf("destroying a mailbox that holds only a message marked deleted: %v", out)
	}
}

func TestMailboxSetRefuses(t *testing.T) {
	f := newWritableFixture(t)
	inbox, sent := f.mailbox("INBOX"), f.mailbox("Sent")
	before := f.mailboxState()
	for _, tc := range []struct {
		name string
		box  map[string]any
		prop string
	}{
		{"a role", map[string]any{"name": "Trash2", "role": "trash"}, "role"},
		{"the delimiter in the name", map[string]any{"name": "a/b"}, "name"},
		{"no name", map[string]any{}, "name"},
		{"a name that exists", map[string]any{"name": "Sent"}, "name"},
		{"another inbox", map[string]any{"name": "inbox"}, "name"},
		{"an unknown parent", map[string]any{"name": "x", "parentId": "mnothere"}, "parentId"},
		{"a parent made nowhere", map[string]any{"name": "x", "parentId": "#nothere"}, "parentId"},
		{"a property of the server's", map[string]any{"name": "x", "totalEmails": 3}, "totalEmails"},
	} {
		out := f.mailboxSet(map[string]any{"create": map[string]any{"k1": tc.box}})
		if e := setErr(out, "notCreated", "k1"); e["type"] != "invalidProperties" || asJSON(e["properties"]) != `["`+tc.prop+`"]` {
			t.Errorf("%s: %v", tc.name, out)
		}
	}
	for _, tc := range []struct {
		name  string
		id    string
		patch map[string]any
		typ   string
	}{
		{"renaming the inbox", inbox, map[string]any{"name": "Post"}, "forbidden"},
		{"a role", sent, map[string]any{"role": "trash"}, "invalidProperties"},
		{"into itself", sent, map[string]any{"parentId": sent}, "invalidProperties"},
		{"onto another", sent, map[string]any{"name": "INBOX"}, "invalidProperties"},
		{"an unknown mailbox", "mnothere", map[string]any{"name": "x"}, "notFound"},
	} {
		out := f.mailboxSet(map[string]any{"update": map[string]any{tc.id: tc.patch}})
		if e := setErr(out, "notUpdated", tc.id); e["type"] != tc.typ {
			t.Errorf("%s: %v", tc.name, out)
		}
	}
	out := f.mailboxSet(map[string]any{"destroy": []string{inbox, "mnothere"}})
	if setErr(out, "notDestroyed", inbox)["type"] != "forbidden" || setErr(out, "notDestroyed", "mnothere")["type"] != "notFound" {
		t.Errorf("destroying the inbox: %v", out)
	}
	if f.mailboxState() != before {
		t.Error("a refused change changed something")
	}
	for _, cmd := range f.imap.Commands() {
		switch cmd {
		case "CREATE", "RENAME", "DELETE":
			t.Errorf("a refused change sent %s", cmd)
		}
	}
	if name, out := f.call("Mailbox/set", map[string]any{"ifInState": "nonsense"}); errorType(name, out) != "stateMismatch" {
		t.Errorf("a wrong ifInState: %s %v", name, out)
	}
	ro := newFixture(t)
	if name, out := ro.call("Mailbox/set", map[string]any{}); errorType(name, out) != "accountReadOnly" {
		t.Errorf("a read-only account: %s %v", name, out)
	}
}

// Every change Mailbox/set makes, on the server and in the index, falls in
// one turn of ChangeFolders, which sweeps of the index wait for.
func TestMailboxSetTakesItsTurn(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	change := f.src.ChangeFolders
	var (
		turns      int
		sent       []string // the commands the server was sent in the last turn
		start, end string   // the index's mailbox state as the last turn began and ended
	)
	f.src.ChangeFolders = func(ctx context.Context, fn func(func(context.Context, ...string) error) error) error {
		return change(ctx, func(sync func(context.Context, ...string) error) error {
			turns++
			before := len(f.imap.Commands())
			start, _ = f.idx.State(ctx, store.TypeMailbox)
			err := fn(sync)
			end, _ = f.idx.State(ctx, store.TypeMailbox)
			sent = f.imap.Commands()[before:]
			return err
		})
	}
	check := func(what, command string, out map[string]any) {
		t.Helper()
		if !slices.Contains(sent, command) {
			t.Errorf("%s: the server was sent %v in the turn, no %s", what, sent, command)
		}
		if out["oldState"] != start || out["newState"] != end || start == end || f.mailboxState() != end {
			t.Errorf("%s: states %v and %v, in the turn %s to %s, now %s", what, out["oldState"], out["newState"], start, end, f.mailboxState())
		}
	}

	out := f.mailboxSet(map[string]any{"create": map[string]any{"k": map[string]any{"name": "Receipts"}}})
	id := createdID(t, out, "k")
	check("create", "CREATE", out)
	out = f.mailboxSet(map[string]any{"update": map[string]any{id: map[string]any{"name": "Bills"}}})
	if asJSON(out["updated"]) != `{"`+id+`":null}` {
		t.Errorf("rename: %v", out)
	}
	check("rename", "RENAME", out)
	out = f.mailboxSet(map[string]any{"destroy": []string{id}})
	if asJSON(out["destroyed"]) != `["`+id+`"]` {
		t.Errorf("destroy: %v", out)
	}
	check("destroy", "DELETE", out)
	if turns != 3 {
		t.Errorf("%d turns for three calls", turns)
	}
}
