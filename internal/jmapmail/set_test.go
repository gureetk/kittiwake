package jmapmail

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/store"
)

// serverFlags returns a message's flags as the mail server has them,
// sorted.
func (f *fixture) serverFlags(folder string, uid uint32) []string {
	f.t.Helper()
	c, err := f.reader.Contents(context.Background(), folder)
	if err != nil {
		f.t.Fatal(err)
	}
	flags := c.Flags[uid]
	slices.Sort(flags)
	return flags
}

// emailState returns the account's state for messages.
func (f *fixture) emailState() string {
	f.t.Helper()
	_, out := f.call("Email/get", map[string]any{"ids": []string{}})
	return out["state"].(string)
}

// set calls Email/set and fails the test unless it answers as such.
func (f *fixture) set(args map[string]any) map[string]any {
	f.t.Helper()
	name, out := f.call("Email/set", args)
	if name != "Email/set" {
		f.t.Fatalf("Email/set answered %s: %v", name, out)
	}
	return out
}

func setErr(out map[string]any, field, id string) map[string]any {
	m, _ := out[field].(map[string]any)
	e, _ := m[id].(map[string]any)
	return e
}

func TestEmailSetKeywords(t *testing.T) {
	f := newWritableFixture(t)
	id, uid := f.id("alternative"), f.uids["alternative"]
	before := f.emailState()

	out := f.set(map[string]any{"ifInState": before, "update": map[string]any{id: map[string]any{
		"keywords/$seen": true, "keywords/$Flagged": true, "keywords/$label1": true}}})
	if asJSON(out["updated"]) != `{"`+id+`":null}` || out["oldState"] != before || out["newState"] == before {
		t.Fatalf("Email/set: %v", out)
	}
	if got := f.serverFlags("INBOX", uid); !slices.Equal(got, []string{"$label1", `\Flagged`, `\Seen`}) {
		t.Errorf("on the server: %v", got)
	}
	if got := f.get(id, map[string]any{"properties": []string{"keywords"}})["keywords"]; asJSON(got) != `{"$flagged":true,"$label1":true,"$seen":true}` {
		t.Errorf("keywords now %v", got)
	}
	_, changes := f.call("Email/changes", map[string]any{"sinceState": before})
	if asJSON(changes["updated"]) != `["`+id+`"]` || changes["newState"] != out["newState"] {
		t.Errorf("Email/changes: %v", changes)
	}

	// Taking one away, and setting them whole.
	f.set(map[string]any{"update": map[string]any{id: map[string]any{"keywords/$flagged": nil}}})
	if got := f.serverFlags("INBOX", uid); !slices.Equal(got, []string{"$label1", `\Seen`}) {
		t.Errorf("after removing one: %v", got)
	}
	f.set(map[string]any{"update": map[string]any{id: map[string]any{"keywords": map[string]any{"$answered": true, "$Work": true}}}})
	if got := f.serverFlags("INBOX", uid); !slices.Equal(got, []string{"$work", `\Answered`}) {
		t.Errorf("after setting them whole: %v", got)
	}

	// A sync finds nothing more to change.
	after := f.emailState()
	f.sweep()
	if f.emailState() != after {
		t.Error("the sync after Email/set changed the state")
	}

	// Several messages at once, and the same change twice.
	other := f.id("attachment")
	out = f.set(map[string]any{"update": map[string]any{
		id: map[string]any{"keywords/$seen": true}, other: map[string]any{"keywords/$seen": true}}})
	if len(out["updated"].(map[string]any)) != 2 || !slices.Contains(f.serverFlags("INBOX", f.uids["attachment"]), `\Seen`) {
		t.Errorf("two at once: %v", out)
	}
	state := f.emailState()
	f.set(map[string]any{"update": map[string]any{other: map[string]any{"keywords/$seen": true}}})
	if f.emailState() != state {
		t.Error("a change to what was already so moved the state")
	}
}

func TestEmailSetMove(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caps   []imap.Cap
		silent bool // the server does not say where messages went
	}{
		{"with MOVE and UIDPLUS", []imap.Cap{imap.CapMove, imap.CapUIDPlus}, false},
		{"without either", nil, false},
		{"without either, saying nothing", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWritableFixture(t, tc.caps...)
			f.imap.HideCopyUIDs(tc.silent)
			id := f.id("plain")
			inbox, sent, garden := f.mailbox("INBOX"), f.mailbox("Sent"), f.mailbox("Projects/Garden")
			thread := f.get(id, map[string]any{"properties": []string{"threadId"}})["threadId"]

			out := f.set(map[string]any{"update": map[string]any{id: map[string]any{
				"mailboxIds/" + inbox: nil, "mailboxIds/" + garden: true, "keywords/$flagged": true}}})
			if asJSON(out["updated"]) != `{"`+id+`":null}` {
				t.Fatalf("Email/set: %v", out)
			}
			// A server that does not say where a message went has both
			// folders synced, and the message keeps its id.
			c := f.changedFolders()
			switch {
			case tc.silent && (!slices.Contains(c, "INBOX") || !slices.Contains(c, "Projects/Garden")):
				t.Errorf("folders to sync: %v", c)
			case !tc.silent && len(c) != 0:
				t.Errorf("folders to sync though the server said where it went: %v", c)
			}
			if tc.silent {
				f.sweep()
			}
			got := f.get(id, map[string]any{"properties": []string{"mailboxIds", "keywords", "threadId"}})
			if asJSON(got["mailboxIds"]) != `{"`+garden+`":true}` || got["threadId"] != thread ||
				asJSON(got["keywords"]) != `{"$flagged":true,"$seen":true,"$work":true}` {
				t.Errorf("after the move: %v", got)
			}
			garden2, err := f.reader.Contents(context.Background(), "Projects/Garden")
			if err != nil || len(garden2.Flags) != 1 {
				t.Errorf("Projects/Garden holds %v, %v", garden2, err)
			}
			state := f.emailState()
			f.sweep()
			if f.emailState() != state {
				t.Error("the sync after the move changed the state")
			}

			// Whole, to the Sent folder.
			f.set(map[string]any{"update": map[string]any{id: map[string]any{"mailboxIds": map[string]any{sent: true}}}})
			f.sweep()
			if got := f.get(id, map[string]any{"properties": []string{"mailboxIds"}}); asJSON(got["mailboxIds"]) != `{"`+sent+`":true}` {
				t.Errorf("after the second move: %v", got)
			}
		})
	}
}

func TestEmailSetDestroy(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []imap.Cap
	}{
		{"with UIDPLUS", []imap.Cap{imap.CapUIDPlus}},
		{"without", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWritableFixture(t, tc.caps...)
			id, uid := f.id("attachment"), f.uids["attachment"]
			thread := f.get(id, map[string]any{"properties": []string{"threadId"}})["threadId"].(string)
			before := f.emailState()
			out := f.set(map[string]any{"destroy": []string{id, "enothere"}})
			if asJSON(out["destroyed"]) != `["`+id+`"]` || setErr(out, "notDestroyed", "enothere")["type"] != "notFound" {
				t.Fatalf("Email/set: %v", out)
			}
			flags, there := f.serverFlags("INBOX", uid), slices.Contains(f.serverFlagsUIDs("INBOX"), uid)
			if tc.caps != nil && there || tc.caps == nil && !slices.Contains(flags, `\Deleted`) {
				t.Errorf("on the server: there %v, flags %v", there, flags)
			}
			_, got := f.call("Email/get", map[string]any{"ids": []string{id}})
			if asJSON(got["notFound"]) != `["`+id+`"]` {
				t.Errorf("Email/get after destroying: %v", got)
			}
			_, threads := f.call("Thread/get", map[string]any{"ids": []string{thread}})
			if asJSON(threads["notFound"]) != `["`+thread+`"]` {
				t.Errorf("its thread: %v", threads)
			}
			_, changes := f.call("Email/changes", map[string]any{"sinceState": before})
			if asJSON(changes["destroyed"]) != `["`+id+`"]` {
				t.Errorf("Email/changes: %v", changes)
			}
			state := f.emailState()
			f.sweep()
			if f.emailState() != state {
				t.Error("the sync after destroying changed the state")
			}
		})
	}
}

// A message both updated and destroyed in one call is destroyed where it
// is. Its update is checked, and not carried out: a move first would leave
// the message alive in the folder it went to.
func TestEmailSetUpdateAndDestroy(t *testing.T) {
	f := newWritableFixture(t, imap.CapMove, imap.CapUIDPlus)
	id, uid := f.id("attachment"), f.uids["attachment"]
	bad := f.id("alternative")
	garden := f.mailbox("Projects/Garden")
	// The same holds for a message made in the same call and named by its
	// creation id.
	out := f.set(map[string]any{
		"create": map[string]any{"k": map[string]any{
			"mailboxIds": map[string]bool{f.mailbox("INBOX"): true},
			"subject":    "Short-lived",
			"textBody":   []map[string]any{{"partId": "t", "type": "text/plain"}},
			"bodyValues": map[string]any{"t": map[string]any{"value": "Gone soon.\n"}},
		}},
		"update": map[string]any{
			id:   map[string]any{"mailboxIds": map[string]any{garden: true}, "keywords/$flagged": true},
			bad:  map[string]any{"subject": "no"},
			"#k": map[string]any{"mailboxIds": map[string]any{garden: true}},
		},
		"destroy": []string{id, bad, "#k"},
	})
	made, _ := out["created"].(map[string]any)["k"].(map[string]any)["id"].(string)
	if asJSON(out["updated"]) != `{"#k":null,"`+id+`":null}` || setErr(out, "notUpdated", bad)["type"] != "invalidProperties" {
		t.Errorf("updated %v, not updated %v", out["updated"], out["notUpdated"])
	}
	if destroyed := strs(out["destroyed"]); made == "" || !slices.Equal(destroyed, []string{id, bad, made}) {
		t.Errorf("destroyed %v, made %q", destroyed, made)
	}
	if uids := f.serverFlagsUIDs("Projects/Garden"); len(uids) != 0 {
		t.Errorf("Projects/Garden holds %v", uids)
	}
	if slices.Contains(f.serverFlagsUIDs("INBOX"), uid) {
		t.Error("the message is still in the inbox")
	}
	f.sweep()
	_, got := f.call("Email/query", map[string]any{"filter": map[string]any{"inMailbox": garden}})
	if ids := got["ids"].([]any); len(ids) != 0 {
		t.Errorf("after a sync Projects/Garden holds %v", ids)
	}
}

// serverFlagsUIDs returns the UIDs in a folder on the server.
func (f *fixture) serverFlagsUIDs(folder string) []uint32 {
	f.t.Helper()
	c, err := f.reader.Contents(context.Background(), folder)
	if err != nil {
		f.t.Fatal(err)
	}
	var uids []uint32
	for uid := range c.Flags {
		uids = append(uids, uid)
	}
	return uids
}

func TestEmailSetRefuses(t *testing.T) {
	f := newWritableFixture(t)
	id := f.id("alternative")
	inbox, sent := f.mailbox("INBOX"), f.mailbox("Sent")
	before := f.emailState()

	cases := []struct {
		name  string
		patch map[string]any
		typ   string
		prop  string
	}{
		{"a property that cannot change", map[string]any{"subject": "new"}, "invalidProperties", "subject"},
		{"keywords not true", map[string]any{"keywords": map[string]any{"$seen": false}}, "invalidProperties", "keywords"},
		{"keywords not an object", map[string]any{"keywords": []string{"$seen"}}, "invalidProperties", "keywords"},
		{"a bad keyword", map[string]any{"keywords/bad(word": true}, "invalidProperties", "keywords"},
		{"a keyword set to false", map[string]any{"keywords/$seen": false}, "invalidPatch", ""},
		{"too deep", map[string]any{"keywords/$seen/x": true}, "invalidPatch", ""},
		{"whole and in part", map[string]any{"keywords": map[string]any{}, "keywords/$seen": true}, "invalidPatch", ""},
		{"no mailbox", map[string]any{"mailboxIds/" + inbox: nil}, "invalidProperties", "mailboxIds"},
		{"two mailboxes", map[string]any{"mailboxIds/" + sent: true}, "tooManyMailboxes", "mailboxIds"},
		{"an unknown mailbox", map[string]any{"mailboxIds": map[string]any{"mnothere": true}}, "invalidProperties", "mailboxIds"},
	}
	for _, tc := range cases {
		out := f.set(map[string]any{"update": map[string]any{id: tc.patch}})
		e := setErr(out, "notUpdated", id)
		if e["type"] != tc.typ || tc.prop != "" && asJSON(e["properties"]) != `["`+tc.prop+`"]` {
			t.Errorf("%s: %v", tc.name, out)
		}
	}
	out := f.set(map[string]any{"update": map[string]any{"enothere": map[string]any{"keywords/$seen": true}},
		"create": map[string]any{"k1": map[string]any{}}})
	if setErr(out, "notUpdated", "enothere")["type"] != "notFound" || setErr(out, "notCreated", "k1")["type"] != "invalidProperties" {
		t.Errorf("an unknown message and a creation without a mailbox: %v", out)
	}
	if f.emailState() != before {
		t.Error("a refused update changed something")
	}
	for _, cmd := range f.imap.Commands() {
		if cmd == "UID STORE" || cmd == "UID MOVE" || cmd == "UID COPY" {
			t.Errorf("a refused update sent %s", cmd)
		}
	}

	if name, out := f.call("Email/set", map[string]any{"ifInState": "nonsense", "update": map[string]any{id: map[string]any{"keywords/$seen": true}}}); errorType(name, out) != "stateMismatch" {
		t.Errorf("a wrong ifInState: %s %v", name, out)
	}
}

// A folder the server has renumbered since the index last looked: the
// update fails as not found, and the folder is synced.
func TestEmailSetRenumbered(t *testing.T) {
	f := newWritableFixture(t)
	id := f.id("alternative")
	f.imap.ReplaceFolder("INBOX")
	out := f.set(map[string]any{"update": map[string]any{id: map[string]any{"keywords/$seen": true}}})
	if setErr(out, "notUpdated", id)["type"] != "notFound" || !slices.Contains(f.changedFolders(), "INBOX") {
		t.Errorf("Email/set: %v; folders to sync %v", out, f.changedFolders())
	}
}

func TestEmailSetReadOnly(t *testing.T) {
	f := newFixture(t)
	name, out := f.call("Email/set", map[string]any{"update": map[string]any{f.id("plain"): map[string]any{"keywords/$seen": true}}})
	if errorType(name, out) != "accountReadOnly" {
		t.Errorf("Email/set on an account without a writer: %s %v", name, out)
	}
	_, boxes := f.call("Mailbox/get", map[string]any{"ids": []string{f.mailbox("INBOX")}})
	rights := boxes["list"].([]any)[0].(map[string]any)["myRights"].(map[string]any)
	if rights["maySetSeen"] != false || rights["mayRemoveItems"] != false {
		t.Errorf("rights %v", rights)
	}

	w := newWritableFixture(t)
	_, boxes = w.call("Mailbox/get", map[string]any{"ids": []string{w.mailbox("INBOX")}})
	rights = boxes["list"].([]any)[0].(map[string]any)["myRights"].(map[string]any)
	if rights["maySetSeen"] != true || rights["mayAddItems"] != true || rights["mayRename"] != false || rights["mayCreateChild"] != true {
		t.Errorf("rights on a writable account's inbox %v", rights)
	}
}

// A folder that holds only other folders cannot take a message.
func TestPlanUpdateUnselectable(t *testing.T) {
	boxes := map[string]store.Mailbox{
		"m1": {ID: "m1", Name: "INBOX", Selectable: true},
		"m2": {ID: "m2", Name: "Projects", Selectable: false},
	}
	e := store.Email{ID: "e1", MailboxID: "m1", UID: 1}
	if _, serr := planUpdate(e, map[string]json.RawMessage{"mailboxIds": json.RawMessage(`{"m2":true}`)}, boxes); serr == nil || serr.Type != "invalidProperties" {
		t.Errorf("moving into a folder that holds no mail: %+v", serr)
	}
	ch, serr := planUpdate(e, map[string]json.RawMessage{"mailboxIds/m1": json.RawMessage(`true`), "keywords/$SEEN": json.RawMessage(`true`)}, boxes)
	if serr != nil || ch.mailbox != "m1" || !ch.keywords["$seen"] {
		t.Errorf("a patch that keeps the mailbox: %+v %+v", ch, serr)
	}
	if add, remove := flagDiff(map[string]bool{"$flagged": true, "old": true}, map[string]bool{"$seen": true, "old": true, "new": true}); !slices.Equal(add, []string{`\Seen`, "new"}) || !slices.Equal(remove, []string{`\Flagged`}) {
		t.Errorf("flagDiff: +%v -%v", add, remove)
	}
}
