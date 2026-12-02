package store

import (
	"context"
	"slices"
	"testing"
)

func TestRenameMailbox(t *testing.T) {
	ctx := context.Background()
	_, a := open(t)
	apply(t, a, &Batch{
		Folders: append(inbox(),
			FolderInfo{Name: "Projects", Delimiter: "/", Selectable: true},
			FolderInfo{Name: "Projects/Garden", Delimiter: "/", Selectable: true},
			FolderInfo{Name: "Projectsmore", Delimiter: "/", Selectable: true}),
		Syncs: []FolderSync{{Name: "Projects/Garden", UIDValidity: 3, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@x>")}}},
	})
	before := mailboxIDs(t, a)
	state := state(t, a, TypeMailbox)
	email := byUID(t, a, "Projects/Garden")[1].ID

	if err := a.RenameMailbox(ctx, "Projects", "Work", "/"); err != nil {
		t.Fatal(err)
	}
	after := mailboxIDs(t, a)
	if after["Work"] != before["Projects"] || after["Work/Garden"] != before["Projects/Garden"] || after["Projectsmore"] != before["Projectsmore"] {
		t.Fatalf("after renaming: %v, before %v", after, before)
	}
	if _, ok := after["Projects"]; ok {
		t.Fatal("the old name is still there")
	}
	if c := changes(t, a, TypeMailbox, state); !sameSet(c.Updated, []string{before["Projects"], before["Projects/Garden"]}) {
		t.Errorf("mailbox changes %+v", c)
	}
	if got := byUID(t, a, "Work/Garden")[1].ID; got != email {
		t.Errorf("the message in the renamed folder is %q, was %q", got, email)
	}

	// The next sync, which finds the folders under their new names,
	// changes nothing.
	state = stateOf(t, a)
	apply(t, a, &Batch{Folders: append(inbox(),
		FolderInfo{Name: "Work", Delimiter: "/", Selectable: true},
		FolderInfo{Name: "Work/Garden", Delimiter: "/", Selectable: true},
		FolderInfo{Name: "Projectsmore", Delimiter: "/", Selectable: true})})
	if stateOf(t, a) != state {
		t.Error("the sync after renaming changed something")
	}
}

func stateOf(t *testing.T, a *Account) string {
	t.Helper()
	s, err := a.States(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s.Mailbox + s.Email + s.Thread
}

func TestSetSubscribed(t *testing.T) {
	ctx := context.Background()
	_, a := open(t)
	apply(t, a, &Batch{Folders: inbox()})
	id := mailboxIDs(t, a)["Archive"]
	before := state(t, a, TypeMailbox)
	if err := a.SetSubscribed(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	boxes, _ := a.Mailboxes(ctx)
	for _, b := range boxes {
		if b.ID == id && b.Subscribed {
			t.Error("still subscribed")
		}
	}
	if c := changes(t, a, TypeMailbox, before); !sameSet(c.Updated, []string{id}) {
		t.Errorf("changes %+v", c)
	}
	now := state(t, a, TypeMailbox)
	if err := a.SetSubscribed(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if state(t, a, TypeMailbox) != now {
		t.Error("unsubscribing twice moved the state")
	}
}

// A client sees a mailbox by the last part of its name and its parent, the
// nearest folder above it that the server lists. A folder that comes, goes
// or is renamed into place above a mailbox changes both, and so changes
// the mailbox.
func TestAFolderAboveChangesTheMailboxesUnderIt(t *testing.T) {
	_, a := open(t)
	folder := func(name string) FolderInfo { return FolderInfo{Name: name, Delimiter: "/", Selectable: true} }
	apply(t, a, &Batch{Folders: []FolderInfo{folder("INBOX"), folder("Projects/Garden/Seeds"), folder("Elsewhere")}})
	ids := mailboxIDs(t, a)
	seeds := ids["Projects/Garden/Seeds"]
	for _, step := range []struct {
		what string
		do   func()
		want []string
	}{
		{"a folder above made", func() {
			apply(t, a, &Batch{Folders: []FolderInfo{folder("INBOX"), folder("Projects/Garden/Seeds"), folder("Projects"), folder("Elsewhere")}})
		}, []string{seeds}},
		{"another between", func() {
			apply(t, a, &Batch{Folders: []FolderInfo{folder("INBOX"), folder("Projects/Garden/Seeds"), folder("Projects"), folder("Projects/Garden"), folder("Elsewhere")}})
		}, []string{seeds}},
		{"the one between gone", func() {
			apply(t, a, &Batch{Folders: []FolderInfo{folder("INBOX"), folder("Projects/Garden/Seeds"), folder("Projects"), folder("Elsewhere")}})
		}, []string{seeds}},
		{"another renamed into place between", func() {
			if err := a.RenameMailbox(context.Background(), "Elsewhere", "Projects/Garden", "/"); err != nil {
				t.Fatal(err)
			}
		}, []string{seeds}},
	} {
		before := state(t, a, TypeMailbox)
		step.do()
		c := changes(t, a, TypeMailbox, before)
		for _, id := range step.want {
			if !slices.Contains(c.Updated, id) {
				t.Errorf("%s: mailbox changes %+v, want %s among the updated", step.what, c, id)
			}
		}
		if slices.Contains(c.Updated, ids["INBOX"]) {
			t.Errorf("%s: the inbox, which did not change, is among the updated: %+v", step.what, c)
		}
	}
}
