package jmapmail

import (
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// said reports whether a SetError passes on the mail server's own words.
func said(e map[string]any) bool {
	d, _ := e["description"].(string)
	return strings.Contains(d, imaptest.RefusalText())
}

// When the mail server refuses a change, that is its answer about that
// change: the message fails with it, the rest of the call goes on, and the
// client is not told to try again later.
func TestEmailSetRefusedByTheServer(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus, imap.CapMove)
	plain, alt := f.id("plain"), f.id("alternative")
	inbox, garden := f.mailbox("INBOX"), f.mailbox("Projects/Garden")

	f.imap.Refuse("STORE", imap.ResponseCodeNoPerm)
	out := f.set(map[string]any{"update": map[string]any{
		plain: map[string]any{"keywords/$flagged": true},
		alt:   map[string]any{"mailboxIds": map[string]bool{garden: true}},
	}})
	if e := setErr(out, "notUpdated", plain); e["type"] != "forbidden" || !said(e) {
		t.Errorf("keywords the server would not change: %v", out)
	}
	if asJSON(out["updated"]) != `{"`+alt+`":null}` {
		t.Errorf("the move in the same call: %v", out)
	}
	if got := f.get(plain, map[string]any{"properties": []string{"keywords"}}); asJSON(got["keywords"]) != `{"$seen":true,"$work":true}` {
		t.Errorf("the index took the refused change: %v", got)
	}

	out = f.set(map[string]any{"destroy": []string{plain}})
	if e := setErr(out, "notDestroyed", plain); e["type"] != "forbidden" || !said(e) {
		t.Errorf("a message the server would not delete: %v", out)
	}
	if _, got := f.call("Email/get", map[string]any{"ids": []string{plain}}); len(got["list"].([]any)) != 1 {
		t.Errorf("the index dropped a message the server kept: %v", got)
	}
	f.imap.Refuse("STORE", "")

	f.imap.Refuse("MOVE", imap.ResponseCodeOverQuota)
	out = f.set(map[string]any{"update": map[string]any{plain: map[string]any{"mailboxIds": map[string]bool{garden: true}}}})
	if e := setErr(out, "notUpdated", plain); e["type"] != "overQuota" || !said(e) {
		t.Errorf("a move into a full mailbox: %v", out)
	}
	if got := f.get(plain, map[string]any{"properties": []string{"mailboxIds"}}); asJSON(got["mailboxIds"]) != `{"`+inbox+`":true}` {
		t.Errorf("the index moved a message the server kept in place: %v", got)
	}
	if strings.Contains(f.logs.String(), imaptest.RefusalText()) {
		t.Errorf("the mail server's own words are in the log:\n%s", f.logs)
	}
}

func TestAddingRefusedByTheServer(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	garden := f.mailbox("Projects/Garden")
	draft := map[string]any{
		"mailboxIds": map[string]bool{garden: true},
		"subject":    "A draft",
		"textBody":   []map[string]any{{"partId": "t"}},
		"bodyValues": map[string]any{"t": map[string]any{"value": "Not finished yet."}},
	}
	blob := f.blob(draftMsg)

	f.imap.Refuse("APPEND", imap.ResponseCodeOverQuota)
	out := f.set(map[string]any{"create": map[string]any{"k1": draft}})
	if e := setErr(out, "notCreated", "k1"); e["type"] != "overQuota" || !said(e) {
		t.Errorf("creating a message in a full mailbox: %v", out)
	}
	name, out := f.call("Email/import", map[string]any{"emails": map[string]any{"k1": map[string]any{
		"blobId": blob, "mailboxIds": map[string]bool{garden: true}}}})
	if e := setErr(out, "notCreated", "k1"); name != "Email/import" || e["type"] != "overQuota" {
		t.Errorf("importing a message into a full mailbox: %s %v", name, out)
	}
	f.imap.Refuse("APPEND", "")

	// The folder has gone from the server, and the index has not noticed.
	f.imap.RenameFolder("Projects/Garden", "Projects/Yard")
	out = f.set(map[string]any{"create": map[string]any{"k1": draft}})
	if e := setErr(out, "notCreated", "k1"); e["type"] != "invalidProperties" || asJSON(e["properties"]) != `["mailboxIds"]` {
		t.Errorf("creating a message in a folder that has gone: %v", out)
	}
	if !slices.Contains(f.changedFolders(), "Projects/Garden") {
		t.Errorf("no sync of the folder was asked for: %v", f.changedFolders())
	}
}

func TestMailboxSetRefusedByTheServer(t *testing.T) {
	f := newWritableFixture(t)
	garden := f.mailbox("Projects/Garden")
	before := f.mailboxState()

	f.imap.Refuse("CREATE", imap.ResponseCodeNoPerm)
	out := f.mailboxSet(map[string]any{"create": map[string]any{"k1": map[string]any{"name": "New"}}})
	if e := setErr(out, "notCreated", "k1"); e["type"] != "forbidden" || !said(e) {
		t.Errorf("a folder the server would not make: %v", out)
	}
	f.imap.Refuse("CREATE", "")

	// A folder that the server has and the index has not heard of.
	f.imap.CreateFolder("Unseen")
	out = f.mailboxSet(map[string]any{"create": map[string]any{"k1": map[string]any{"name": "Unseen"}}})
	if e := setErr(out, "notCreated", "k1"); e["type"] != "invalidProperties" || asJSON(e["properties"]) != `["name"]` {
		t.Errorf("a folder that exists on the server already: %v", out)
	}

	f.imap.Refuse("RENAME", imap.ResponseCodeNoPerm)
	out = f.mailboxSet(map[string]any{"update": map[string]any{garden: map[string]any{"name": "Yard"}}})
	if e := setErr(out, "notUpdated", garden); e["type"] != "forbidden" || !said(e) {
		t.Errorf("a folder the server would not rename: %v", out)
	}
	if got := f.mailboxObject(garden); got["name"] != "Projects/Garden" {
		t.Errorf("the index renamed a folder the server did not: %v", got)
	}

	f.imap.Refuse("DELETE", imap.ResponseCodeHasChildren)
	out = f.mailboxSet(map[string]any{"destroy": []string{garden}})
	if e := setErr(out, "notDestroyed", garden); e["type"] != "mailboxHasChild" {
		t.Errorf("a folder the server would not delete: %v", out)
	}
	if f.mailboxState() != before {
		t.Error("a refused change changed something in the index")
	}

	// A folder is made even if the server will not subscribe to it, and
	// the client is told which it is.
	f.imap.Refuse("SUBSCRIBE", imap.ResponseCodeNoPerm)
	out = f.mailboxSet(map[string]any{"create": map[string]any{"k1": map[string]any{"name": "Quiet", "isSubscribed": true}}})
	created, _ := out["created"].(map[string]any)["k1"].(map[string]any)
	if created == nil || created["isSubscribed"] != false || !hasFolder(f.serverFolders(), "Quiet") {
		t.Errorf("a folder the server would not subscribe to: %v", out)
	}
	out = f.mailboxSet(map[string]any{"update": map[string]any{garden: map[string]any{"isSubscribed": true}}})
	if e := setErr(out, "notUpdated", garden); e["type"] != "forbidden" {
		t.Errorf("a subscription the server refused: %v", out)
	}
	if strings.Contains(f.logs.String(), imaptest.RefusalText()) {
		t.Errorf("the mail server's own words are in the log:\n%s", f.logs)
	}
}

// A move into a folder that is not as the index has it cannot go into the
// index at once. Both folders are synced instead, and the message keeps its
// id.
func TestEmailSetMoveIntoAChangedFolder(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus, imap.CapMove)
	id := f.id("plain")
	garden := f.mailbox("Projects/Garden")
	f.imap.ReplaceFolder("Projects/Garden") // renumbered since the index looked

	out := f.set(map[string]any{"update": map[string]any{id: map[string]any{"mailboxIds": map[string]bool{garden: true}}}})
	if asJSON(out["updated"]) != `{"`+id+`":null}` {
		t.Fatalf("Email/set: %v", out)
	}
	if c := f.changedFolders(); !slices.Contains(c, "INBOX") || !slices.Contains(c, "Projects/Garden") {
		t.Fatalf("folders to sync: %v, want both", c)
	}
	f.sweep()
	if got := f.get(id, map[string]any{"properties": []string{"mailboxIds"}}); asJSON(got["mailboxIds"]) != `{"`+garden+`":true}` {
		t.Errorf("after the sync: %v", got)
	}
}
