package store

import (
	"context"
	"slices"
	"testing"
)

// twoFolders makes an index with an inbox of three messages, the third
// replying to the first, and an empty archive.
func twoFolders(t *testing.T) (*Account, map[uint32]Indexed, map[string]string) {
	t.Helper()
	_, a := open(t)
	reply := newEmail(3, "<c@x>")
	reply.References = []string{"<a@x>"}
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs: []FolderSync{
			{Name: "INBOX", UIDValidity: 7, SyncedUID: 3, Added: []NewEmail{newEmail(1, "<a@x>"), newEmail(2, "<b@x>"), reply}},
			{Name: "Archive", UIDValidity: 9, SyncedUID: 0},
		},
	})
	return a, byUID(t, a, "INBOX"), mailboxIDs(t, a)
}

func record(t *testing.T, a *Account, w *Written) {
	t.Helper()
	if err := a.Record(context.Background(), w); err != nil {
		t.Fatal(err)
	}
}

func TestRecordFlags(t *testing.T) {
	a, uids, boxes := twoFolders(t)
	id := uids[1].ID
	emailState, boxState, threadState := state(t, a, TypeEmail), state(t, a, TypeMailbox), state(t, a, TypeThread)
	ch := a.Changed()

	record(t, a, &Written{Flags: []WrittenFlags{{ID: id, Flags: FlagSeen | FlagFlagged, Keywords: []string{"$label1"}}}})
	select {
	case <-ch:
	default:
		t.Error("waiters were not told")
	}
	got := emails(t, a, id)[id]
	if got.Flags != FlagSeen|FlagFlagged || !slices.Equal(got.Keywords, []string{"$label1"}) {
		t.Errorf("flags %v %v", got.Flags, got.Keywords)
	}
	if c := changes(t, a, TypeEmail, emailState); !sameSet(c.Updated, []string{id}) {
		t.Errorf("email changes %+v", c)
	}
	if c := changes(t, a, TypeMailbox, boxState); !sameSet(c.Updated, []string{boxes["INBOX"]}) {
		t.Errorf("mailbox changes %+v: the inbox's unread count changed", c)
	}
	if state(t, a, TypeThread) != threadState {
		t.Error("the thread state moved")
	}

	// The same again changes nothing, and wakes nobody.
	emailState = state(t, a, TypeEmail)
	ch = a.Changed()
	record(t, a, &Written{Flags: []WrittenFlags{{ID: id, Flags: FlagSeen | FlagFlagged, Keywords: []string{"$label1"}}}})
	select {
	case <-ch:
		t.Error("waiters told of nothing")
	default:
	}
	if state(t, a, TypeEmail) != emailState {
		t.Error("the email state moved for nothing")
	}

	// The next sync, which finds the server as written, changes nothing.
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 7, SyncedUID: 3, Changed: []FlagChange{
		{UID: 1, Flags: FlagSeen | FlagFlagged, Keywords: []string{"$label1"}}}}}})
	if state(t, a, TypeEmail) != emailState {
		t.Error("a sync that found the same flags moved the state")
	}
}

func TestRecordMove(t *testing.T) {
	a, uids, boxes := twoFolders(t)
	id, thread := uids[1].ID, emails(t, a, uids[1].ID)[uids[1].ID].ThreadID
	emailState, boxState, threadState := state(t, a, TypeEmail), state(t, a, TypeMailbox), state(t, a, TypeThread)

	record(t, a, &Written{Moves: []WrittenMove{{ID: id, Mailbox: boxes["Archive"], UIDValidity: 9, UID: 41}}})
	got := emails(t, a, id)[id]
	if got.MailboxID != boxes["Archive"] || got.UID != 41 || got.ThreadID != thread {
		t.Errorf("moved to %+v", got)
	}
	if c := changes(t, a, TypeEmail, emailState); !sameSet(c.Updated, []string{id}) || len(c.Destroyed)+len(c.Created) != 0 {
		t.Errorf("email changes %+v", c)
	}
	if c := changes(t, a, TypeMailbox, boxState); !sameSet(c.Updated, []string{boxes["INBOX"], boxes["Archive"]}) {
		t.Errorf("mailbox changes %+v", c)
	}
	if state(t, a, TypeThread) != threadState {
		t.Error("the thread state moved")
	}

	// The next syncs find it gone from the inbox and there in the archive,
	// and change nothing.
	emailState = state(t, a, TypeEmail)
	apply(t, a, &Batch{Syncs: []FolderSync{
		{Name: "INBOX", UIDValidity: 7, SyncedUID: 3, Vanished: []uint32{1}},
		{Name: "Archive", UIDValidity: 9, SyncedUID: 41},
	}})
	if state(t, a, TypeEmail) != emailState {
		t.Errorf("the sync after the move changed %+v", changes(t, a, TypeEmail, emailState))
	}

	// A move into a folder under another UIDVALIDITY is left to the sync.
	other := uids[2].ID
	record(t, a, &Written{Moves: []WrittenMove{{ID: other, Mailbox: boxes["Archive"], UIDValidity: 10, UID: 42}}})
	if got := emails(t, a, other)[other]; got.MailboxID != boxes["INBOX"] {
		t.Errorf("moved into a renumbered folder: %+v", got)
	}
}

// A sync that ran between the move on the server and Record took the
// message in its new folder for a new one. Record keeps the message's id
// and drops the copy.
func TestRecordMoveAfterASync(t *testing.T) {
	a, uids, boxes := twoFolders(t)
	id := uids[2].ID
	e := newEmail(41, "<b@x>")
	e.Size++ // not recognised as the same message
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "Archive", UIDValidity: 9, SyncedUID: 41, Added: []NewEmail{e}}}})
	dup := byUID(t, a, "Archive")[41].ID
	if dup == id {
		t.Fatal("the test needs the sync to make a second message")
	}
	emailState := state(t, a, TypeEmail)

	record(t, a, &Written{Moves: []WrittenMove{{ID: id, Mailbox: boxes["Archive"], UIDValidity: 9, UID: 41}}})
	archive := byUID(t, a, "Archive")
	if len(archive) != 1 || archive[41].ID != id {
		t.Errorf("the archive holds %v", archive)
	}
	c := changes(t, a, TypeEmail, emailState)
	if !sameSet(c.Updated, []string{id}) || !sameSet(c.Destroyed, []string{dup}) {
		t.Errorf("email changes %+v", c)
	}
}

func TestRecordRemoved(t *testing.T) {
	a, uids, _ := twoFolders(t)
	first, second, reply := uids[1].ID, uids[2].ID, uids[3].ID
	thread := emails(t, a, first)[first].ThreadID
	lone := emails(t, a, second)[second].ThreadID
	emailState, threadState := state(t, a, TypeEmail), state(t, a, TypeThread)

	record(t, a, &Written{Removed: []string{first, second, "enothere"}})
	if left := byUID(t, a, "INBOX"); len(left) != 1 || left[3].ID != reply {
		t.Fatalf("left %v", left)
	}
	if c := changes(t, a, TypeEmail, emailState); !sameSet(c.Destroyed, []string{first, second}) {
		t.Errorf("email changes %+v", c)
	}
	c := changes(t, a, TypeThread, threadState)
	if !sameSet(c.Updated, []string{thread}) || !sameSet(c.Destroyed, []string{lone}) {
		t.Errorf("thread changes %+v: the reply's thread lives on, the other goes", c)
	}

	// The sync that finds them gone changes nothing.
	emailState = state(t, a, TypeEmail)
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 7, SyncedUID: 3, Vanished: []uint32{1, 2}}}})
	if state(t, a, TypeEmail) != emailState {
		t.Error("the sync after removing changed the state")
	}
}
