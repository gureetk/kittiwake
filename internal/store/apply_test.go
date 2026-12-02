package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// newEmail returns a message for a folder sync. Its size and time follow
// from its UID, so that tests can tell messages apart by them.
func newEmail(uid uint32, messageID string) NewEmail {
	return NewEmail{
		UID:       uid,
		Received:  t0.Add(time.Duration(uid) * time.Minute),
		Size:      1000 + int64(uid),
		MessageID: messageID,
		Header:    fmt.Appendf(nil, "Message-ID: %s\r\nSubject: message %d\r\n", messageID, uid),
	}
}

func inbox() []FolderInfo {
	return []FolderInfo{
		{Name: "INBOX", Role: "inbox", Delimiter: "/", Selectable: true, Subscribed: true},
		{Name: "Archive", Role: "archive", Delimiter: "/", Selectable: true, Subscribed: true},
	}
}

func apply(t *testing.T, a *Account, b *Batch) {
	t.Helper()
	if err := a.Apply(context.Background(), b); err != nil {
		t.Fatal(err)
	}
}

// mailboxIDs returns the mailbox id for each folder name.
func mailboxIDs(t *testing.T, a *Account) map[string]string {
	t.Helper()
	list, err := a.Mailboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]string)
	for _, m := range list {
		ids[m.Name] = m.ID
	}
	return ids
}

// byUID returns the indexed messages of a folder.
func byUID(t *testing.T, a *Account, folder string) map[uint32]Indexed {
	t.Helper()
	_, uids, err := a.Folder(context.Background(), folder)
	if err != nil {
		t.Fatal(err)
	}
	return uids
}

func emails(t *testing.T, a *Account, ids ...string) map[string]Email {
	t.Helper()
	list, _, err := a.Emails(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]Email)
	for _, e := range list {
		out[e.ID] = e
	}
	return out
}

func changes(t *testing.T, a *Account, typ Type, since string) *Changes {
	t.Helper()
	c, err := a.Changes(context.Background(), typ, since, 0)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func state(t *testing.T, a *Account, typ Type) string {
	t.Helper()
	s, err := a.State(context.Background(), typ)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sameSet(got, want []string) bool {
	return len(got) == len(want) && !slices.ContainsFunc(want, func(s string) bool { return !slices.Contains(got, s) })
}

func TestFolders(t *testing.T) {
	_, a := open(t)
	start := state(t, a, TypeMailbox)
	apply(t, a, &Batch{Folders: inbox()})

	list, err := a.Mailboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("%d mailboxes, want 2", len(list))
	}
	ids := mailboxIDs(t, a)
	for _, m := range list {
		if !jmapIDRE.MatchString(m.ID) || m.Delimiter != "/" || !m.Selectable || !m.Subscribed {
			t.Errorf("mailbox %+v", m)
		}
	}
	c := changes(t, a, TypeMailbox, start)
	if !sameSet(c.Created, []string{ids["INBOX"], ids["Archive"]}) || len(c.Updated)+len(c.Destroyed) != 0 {
		t.Fatalf("changes %+v", c)
	}

	// A folder that changes is updated; one that goes is destroyed; one
	// that comes is created.
	mid := c.NewState
	apply(t, a, &Batch{Folders: []FolderInfo{
		{Name: "INBOX", Role: "inbox", Delimiter: "/", Selectable: true, Subscribed: false},
		{Name: "Projects", Delimiter: "/", Selectable: true},
	}})
	after := mailboxIDs(t, a)
	if after["INBOX"] != ids["INBOX"] {
		t.Fatal("the inbox changed id")
	}
	c = changes(t, a, TypeMailbox, mid)
	if !sameSet(c.Created, []string{after["Projects"]}) || !sameSet(c.Updated, []string{ids["INBOX"]}) || !sameSet(c.Destroyed, []string{ids["Archive"]}) {
		t.Fatalf("changes %+v", c)
	}

	// The same list again changes nothing.
	same := state(t, a, TypeMailbox)
	apply(t, a, &Batch{Folders: []FolderInfo{
		{Name: "INBOX", Role: "inbox", Delimiter: "/", Selectable: true, Subscribed: false},
		{Name: "Projects", Delimiter: "/", Selectable: true},
	}})
	if state(t, a, TypeMailbox) != same {
		t.Fatal("an unchanged folder list moved the state")
	}

	if err := a.Apply(context.Background(), &Batch{Folders: []FolderInfo{{Name: "A"}, {Name: "A"}}}); err == nil {
		t.Fatal("a folder listed twice was accepted")
	}
}

func TestAddedAndRead(t *testing.T) {
	_, a := open(t)
	e := newEmail(7, "<one@example.org>")
	e.Flags = FlagSeen | FlagFlagged
	e.Keywords = []string{"$Forwarded", "$seen", "Work", "work"}
	e.Sent = t0.Add(-time.Hour)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 9, SyncedUID: 7, Added: []NewEmail{e}}},
	})

	box, uids, err := a.Folder(context.Background(), "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if box.UIDValidity != 9 || box.SyncedUID != 7 || len(uids) != 1 {
		t.Fatalf("folder %+v with %d messages", box, len(uids))
	}
	id := uids[7].ID
	got := emails(t, a, id, "e-does-not-exist")
	if len(got) != 1 {
		t.Fatalf("%d messages read, want 1", len(got))
	}
	m := got[id]
	switch {
	case m.MailboxID != box.ID, m.UID != 7, m.Size != e.Size, !m.Received.Equal(e.Received), !m.Sent.Equal(e.Sent):
		t.Errorf("message %+v", m)
	case m.Flags != FlagSeen|FlagFlagged:
		t.Errorf("flags %b", m.Flags)
	case !slices.Equal(m.Keywords, []string{"$forwarded", "work"}):
		t.Errorf("keywords %q, want the others in lower case, once each", m.Keywords)
	case string(m.Header) != string(e.Header):
		t.Errorf("header %q", m.Header)
	case m.Summary != nil:
		t.Errorf("summary %q before one was set", m.Summary)
	case !jmapIDRE.MatchString(m.ID) || !jmapIDRE.MatchString(m.ThreadID):
		t.Errorf("ids %q, %q", m.ID, m.ThreadID)
	}

	if err := a.SetSummary(context.Background(), id, []byte("summary")); err != nil {
		t.Fatal(err)
	}
	if got := emails(t, a, id)[id].Summary; string(got) != "summary" {
		t.Errorf("summary %q", got)
	}

	// The same message reported again is not added twice.
	before := state(t, a, TypeEmail)
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 9, SyncedUID: 7, Added: []NewEmail{e}}}})
	if n := len(byUID(t, a, "INBOX")); n != 1 {
		t.Fatalf("%d messages after adding one twice", n)
	}
	if state(t, a, TypeEmail) != before {
		t.Error("adding a message twice moved the state")
	}
}

func TestCounts(t *testing.T) {
	_, a := open(t)
	read, unread, draft := newEmail(1, "<a@x>"), newEmail(2, "<b@x>"), newEmail(3, "<c@x>")
	read.Flags = FlagSeen
	draft.Flags = FlagDraft
	reply := newEmail(4, "<d@x>")
	reply.References = []string{"<a@x>"}
	reply.Flags = FlagSeen
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs: []FolderSync{
			{Name: "INBOX", UIDValidity: 1, SyncedUID: 3, Added: []NewEmail{read, unread, draft}},
			{Name: "Archive", UIDValidity: 1, SyncedUID: 4, Added: []NewEmail{reply}},
		},
	})
	ids := mailboxIDs(t, a)
	_, counts, _, err := a.MailboxCounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := counts[ids["INBOX"]], (Counts{Emails: 3, Unread: 1, Threads: 3, UnreadThreads: 1}); got != want {
		t.Errorf("inbox counts %+v, want %+v", got, want)
	}
	if got, want := counts[ids["Archive"]], (Counts{Emails: 1, Unread: 0, Threads: 1, UnreadThreads: 0}); got != want {
		t.Errorf("archive counts %+v, want %+v", got, want)
	}
}

func TestFlagChanges(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<a@x>"), newEmail(2, "<b@x>")}}},
	})
	uids := byUID(t, a, "INBOX")
	ids := mailboxIDs(t, a)
	emailState, boxState, threadState := state(t, a, TypeEmail), state(t, a, TypeMailbox), state(t, a, TypeThread)

	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Changed: []FlagChange{
		{UID: 1, Flags: FlagSeen, Keywords: []string{"$junk"}},
		{UID: 2}, // as it was
		{UID: 99, Flags: FlagSeen},
	}}}})
	c := changes(t, a, TypeEmail, emailState)
	if !sameSet(c.Updated, []string{uids[1].ID}) || len(c.Created)+len(c.Destroyed) != 0 {
		t.Fatalf("email changes %+v", c)
	}
	if got := emails(t, a, uids[1].ID)[uids[1].ID]; got.Flags != FlagSeen || !slices.Equal(got.Keywords, []string{"$junk"}) {
		t.Fatalf("message %+v", got)
	}
	// The mailbox's counts changed, so the mailbox did; its thread did not.
	if c := changes(t, a, TypeMailbox, boxState); !sameSet(c.Updated, []string{ids["INBOX"]}) {
		t.Fatalf("mailbox changes %+v", c)
	}
	if state(t, a, TypeThread) != threadState {
		t.Fatal("a flag change moved the thread state")
	}
}

func TestVanished(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<a@x>"), newEmail(2, "")}}},
	})
	uids := byUID(t, a, "INBOX")
	before, threadsBefore := state(t, a, TypeEmail), state(t, a, TypeThread)
	gone := emails(t, a, uids[1].ID, uids[2].ID)

	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Vanished: []uint32{1, 2, 50}}}})
	if n := len(byUID(t, a, "INBOX")); n != 0 {
		t.Fatalf("%d messages left", n)
	}
	c := changes(t, a, TypeEmail, before)
	if !sameSet(c.Destroyed, []string{uids[1].ID, uids[2].ID}) || len(c.Created)+len(c.Updated) != 0 {
		t.Fatalf("email changes %+v", c)
	}
	tc := changes(t, a, TypeThread, threadsBefore)
	if !sameSet(tc.Destroyed, []string{gone[uids[1].ID].ThreadID, gone[uids[2].ID].ThreadID}) {
		t.Fatalf("thread changes %+v", tc)
	}
}

// A message that leaves one folder and turns up in another keeps its id.
func TestMoveKeepsTheID(t *testing.T) {
	_, a := open(t)
	moving := newEmail(5, "<moving@example.org>")
	moving.Flags = FlagSeen
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Added: []NewEmail{moving, newEmail(6, "<staying@example.org>")}}},
	})
	id := byUID(t, a, "INBOX")[5].ID
	thread := emails(t, a, id)[id].ThreadID
	before, threadsBefore := state(t, a, TypeEmail), state(t, a, TypeThread)

	arrived := moving
	arrived.UID = 40
	arrived.Flags = FlagSeen | FlagFlagged
	apply(t, a, &Batch{Syncs: []FolderSync{
		{Name: "INBOX", UIDValidity: 1, SyncedUID: 6, Vanished: []uint32{5}},
		{Name: "Archive", UIDValidity: 3, SyncedUID: 40, Added: []NewEmail{arrived}},
	}})

	if got := byUID(t, a, "Archive")[40].ID; got != id {
		t.Fatalf("the moved message is %q, was %q", got, id)
	}
	m := emails(t, a, id)[id]
	if m.MailboxID != mailboxIDs(t, a)["Archive"] || m.UID != 40 || m.Flags != FlagSeen|FlagFlagged || m.ThreadID != thread {
		t.Fatalf("moved message %+v", m)
	}
	c := changes(t, a, TypeEmail, before)
	if !sameSet(c.Updated, []string{id}) || len(c.Created)+len(c.Destroyed) != 0 {
		t.Fatalf("email changes %+v", c)
	}
	if state(t, a, TypeThread) != threadsBefore {
		t.Fatal("a move changed a thread")
	}
}

// A message with the same Message-ID but a different size is a different
// message, as is one without a Message-ID.
func TestMoveNeedsAMatch(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<same@x>"), newEmail(2, "")}}},
	})
	old := byUID(t, a, "INBOX")
	other := newEmail(1, "<same@x>")
	other.UID, other.Size = 10, 5
	noID := newEmail(2, "")
	noID.UID = 11
	apply(t, a, &Batch{Syncs: []FolderSync{
		{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Vanished: []uint32{1, 2}},
		{Name: "Archive", UIDValidity: 1, SyncedUID: 11, Added: []NewEmail{other, noID}},
	}})
	now := byUID(t, a, "Archive")
	if now[10].ID == old[1].ID || now[11].ID == old[2].ID {
		t.Fatal("a different message took over an id")
	}
}

// Two copies of a message move together and keep an id each.
func TestMoveOfCopies(t *testing.T) {
	_, a := open(t)
	one, two := newEmail(1, "<copy@x>"), newEmail(1, "<copy@x>")
	two.UID = 2
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{one, two}}},
	})
	old := byUID(t, a, "INBOX")
	one.UID, two.UID = 7, 8
	apply(t, a, &Batch{Syncs: []FolderSync{
		{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Vanished: []uint32{1, 2}},
		{Name: "Archive", UIDValidity: 1, SyncedUID: 8, Added: []NewEmail{one, two}},
	}})
	now := byUID(t, a, "Archive")
	if !sameSet([]string{now[7].ID, now[8].ID}, []string{old[1].ID, old[2].ID}) {
		t.Fatalf("ids %v, want %v", now, old)
	}
}

// When another client renames a folder, the mailbox is replaced, and the
// messages keep their ids.
func TestRenamedFolder(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "Archive", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<a@x>"), newEmail(2, "<b@x>")}}},
	})
	old := byUID(t, a, "Archive")
	oldBox := mailboxIDs(t, a)["Archive"]
	before := state(t, a, TypeEmail)

	apply(t, a, &Batch{
		Folders: []FolderInfo{inbox()[0], {Name: "Old mail", Delimiter: "/", Selectable: true}},
		Syncs:   []FolderSync{{Name: "Old mail", UIDValidity: 5, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<a@x>"), newEmail(2, "<b@x>")}}},
	})
	now := byUID(t, a, "Old mail")
	if now[1].ID != old[1].ID || now[2].ID != old[2].ID {
		t.Fatal("messages in a renamed folder changed ids")
	}
	if _, ok := mailboxIDs(t, a)["Archive"]; ok {
		t.Fatal("the old folder is still there")
	}
	c := changes(t, a, TypeEmail, before)
	if !sameSet(c.Updated, []string{old[1].ID, old[2].ID}) || len(c.Destroyed) != 0 {
		t.Fatalf("email changes %+v", c)
	}
	mc := changes(t, a, TypeMailbox, before)
	if !slices.Contains(mc.Destroyed, oldBox) {
		t.Fatalf("mailbox changes %+v", mc)
	}
}

// A folder the server has renumbered keeps its messages' ids.
func TestRenumberedFolder(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 9, Added: []NewEmail{newEmail(8, "<a@x>"), newEmail(9, "<b@x>")}}},
	})
	old := byUID(t, a, "INBOX")
	// After renumbering, the same messages are 1 and 2, and a new one is 3
	// at the UID the first one had. Sizes follow the messages.
	a1, b2, c3 := newEmail(8, "<a@x>"), newEmail(9, "<b@x>"), newEmail(3, "<c@x>")
	a1.UID, b2.UID = 1, 2
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 2, SyncedUID: 3, Added: []NewEmail{a1, b2, c3}}}})
	now := byUID(t, a, "INBOX")
	if len(now) != 3 || now[1].ID != old[8].ID || now[2].ID != old[9].ID {
		t.Fatalf("after renumbering: %v, before %v", now, old)
	}
	if box, _, _ := a.Folder(context.Background(), "INBOX"); box.UIDValidity != 2 {
		t.Fatalf("uidvalidity %d", box.UIDValidity)
	}
}

func TestThreads(t *testing.T) {
	_, a := open(t)
	// A reply that arrives before the message it answers, a reply to the
	// reply that names only its parent, and an unrelated message.
	reply := newEmail(2, "<reply@x>")
	reply.References = []string{"<first@x>"}
	first := newEmail(1, "<first@x>")
	again := newEmail(3, "<again@x>")
	again.References = []string{"<reply@x>"}
	other := newEmail(4, "<other@x>")
	alone := newEmail(5, "")

	start := state(t, a, TypeThread)
	apply(t, a, &Batch{Folders: inbox(), Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{reply}}}})
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Added: []NewEmail{first, again, other, alone}}}})

	uids := byUID(t, a, "INBOX")
	all := emails(t, a, uids[1].ID, uids[2].ID, uids[3].ID, uids[4].ID, uids[5].ID)
	thread := all[uids[2].ID].ThreadID
	if all[uids[1].ID].ThreadID != thread || all[uids[3].ID].ThreadID != thread {
		t.Fatal("a conversation is split across threads")
	}
	if all[uids[4].ID].ThreadID == thread || all[uids[5].ID].ThreadID == thread || all[uids[4].ID].ThreadID == all[uids[5].ID].ThreadID {
		t.Fatal("unrelated messages share a thread")
	}

	got, _, err := a.Threads(context.Background(), []string{thread, "t-none"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{uids[1].ID, uids[2].ID, uids[3].ID}; !slices.Equal(got[thread], want) {
		t.Fatalf("thread holds %v, want %v oldest first", got[thread], want)
	}
	if _, ok := got["t-none"]; ok {
		t.Fatal("a thread that does not exist was found")
	}
	of, err := a.ThreadsOf(context.Background(), []string{uids[1].ID, uids[4].ID, uids[3].ID, "e-none"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{thread, all[uids[4].ID].ThreadID}; !sameSet(of, want) {
		t.Fatalf("the threads of three messages, two in one thread: %v, want %v", of, want)
	}
	if c := changes(t, a, TypeThread, start); len(c.Created) != 3 || len(c.Destroyed) != 0 {
		t.Fatalf("thread changes %+v, want 3 created", c)
	}

	// Once the whole conversation is gone, a new message in it starts a new
	// thread: a thread id is never used again.
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Vanished: []uint32{1, 2, 3}}}})
	late := newEmail(6, "<late@x>")
	late.References = []string{"<first@x>", "<reply@x>"}
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 6, Added: []NewEmail{late}}}})
	id := byUID(t, a, "INBOX")[6].ID
	if got := emails(t, a, id)[id].ThreadID; got == thread {
		t.Fatal("a destroyed thread came back")
	}
}

func TestChangesPaging(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{Folders: inbox()})
	start := state(t, a, TypeEmail)
	var added []NewEmail
	for uid := uint32(1); uid <= 10; uid++ {
		added = append(added, newEmail(uid, fmt.Sprintf("<%d@x>", uid)))
	}
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 10, Added: added}}})
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 10, Changed: []FlagChange{{UID: 1, Flags: FlagSeen}}}}})

	var created, updated []string
	for since, pages := start, 0; ; pages++ {
		if pages > 10 {
			t.Fatal("paging does not end")
		}
		c, err := a.Changes(context.Background(), TypeEmail, since, 3)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(c.Created) + len(c.Updated) + len(c.Destroyed); n > 3 {
			t.Fatalf("%d changes in a page of 3", n)
		}
		created = append(created, c.Created...)
		updated = append(updated, c.Updated...)
		since = c.NewState
		if !c.HasMore {
			if c.NewState != state(t, a, TypeEmail) {
				t.Fatalf("the last page ends at %s, the state is %s", c.NewState, state(t, a, TypeEmail))
			}
			break
		}
	}
	// Every message is announced as created exactly once. The first was
	// changed after it was created, which a client paging through hears of
	// as an update on a later page.
	slices.Sort(created)
	if len(created) != 10 || len(slices.Compact(created)) != 10 {
		t.Fatalf("created %v, want 10 distinct", created)
	}
	for _, id := range updated {
		if !slices.Contains(created, id) {
			t.Fatalf("%s was updated before the client heard it was created", id)
		}
	}

	// Without paging, a client that was there for neither only needs to
	// hear that it was created.
	c := changes(t, a, TypeEmail, start)
	if len(c.Created) != 10 || len(c.Updated) != 0 || c.HasMore {
		t.Fatalf("created %d, updated %d; want 10 and 0", len(c.Created), len(c.Updated))
	}

	// Nothing since the current state.
	c = changes(t, a, TypeEmail, state(t, a, TypeEmail))
	if len(c.Created)+len(c.Updated)+len(c.Destroyed) != 0 || c.HasMore {
		t.Fatalf("changes since now: %+v", c)
	}
}

func TestChangesCameAndWent(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{Folders: inbox()})
	start := state(t, a, TypeEmail)
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@x>")}}}})
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Vanished: []uint32{1}}}})
	c := changes(t, a, TypeEmail, start)
	if len(c.Created)+len(c.Updated)+len(c.Destroyed) != 0 {
		t.Fatalf("a message that came and went shows as %+v", c)
	}
}

func TestChangesFromBadStates(t *testing.T) {
	st, a := open(t)
	apply(t, a, &Batch{Folders: inbox()})
	now := state(t, a, TypeMailbox)
	gen, num, _ := cutState(now)
	for _, bad := range []string{
		"", "nonsense", now + "0", gen + ".999999", "zzzzzz." + num, gen + ".-1", gen + ".01", gen + ".1.2",
	} {
		if _, err := a.Changes(context.Background(), TypeMailbox, bad, 0); !errors.Is(err, ErrCannotCalculate) {
			t.Errorf("changes since %q: %v, want ErrCannotCalculate", bad, err)
		}
	}

	// Once the log has forgotten destroyed objects, states from before that
	// cannot be worked from, and later ones still can.
	st.tombstones = 2
	old := state(t, a, TypeEmail)
	var added []NewEmail
	var uids []uint32
	for uid := uint32(1); uid <= 5; uid++ {
		added = append(added, newEmail(uid, ""))
		uids = append(uids, uid)
	}
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Added: added}}})
	mid := state(t, a, TypeEmail)
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Vanished: uids}}})
	if _, err := a.Changes(context.Background(), TypeEmail, old, 0); !errors.Is(err, ErrCannotCalculate) {
		t.Fatalf("changes from before the forgotten ones: %v", err)
	}
	if _, err := a.Changes(context.Background(), TypeEmail, mid, 0); !errors.Is(err, ErrCannotCalculate) {
		t.Fatalf("changes from a state whose destroyed objects were forgotten: %v", err)
	}
	if _, err := a.Changes(context.Background(), TypeEmail, state(t, a, TypeEmail), 0); err != nil {
		t.Fatalf("changes from the current state: %v", err)
	}
}

func cutState(s string) (gen, num string, ok bool) {
	for i := range s {
		if s[i] == '.' {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}

// A state from another index file, as after it was deleted and built
// again, is not accepted.
func TestStateFromAnotherIndex(t *testing.T) {
	_, a := open(t)
	_, b := open(t)
	apply(t, a, &Batch{Folders: inbox()})
	apply(t, b, &Batch{Folders: inbox()})
	if _, err := b.Changes(context.Background(), TypeMailbox, state(t, a, TypeMailbox), 0); !errors.Is(err, ErrCannotCalculate) {
		t.Fatalf("got %v, want ErrCannotCalculate", err)
	}
}

// A sync that reports a message the index already has at that UID, while a
// copy of it has just left another folder, does not fail.
func TestAddedTwiceDuringAMove(t *testing.T) {
	_, a := open(t)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs: []FolderSync{
			{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@x>")}},
			{Name: "Archive", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@x>")}},
		},
	})
	kept := byUID(t, a, "Archive")[1].ID
	apply(t, a, &Batch{Syncs: []FolderSync{
		{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Vanished: []uint32{1}},
		{Name: "Archive", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@x>")}},
	}})
	if got := byUID(t, a, "Archive"); len(got) != 1 || got[1].ID != kept {
		t.Fatalf("archive holds %v, want only %s", got, kept)
	}
	if n := len(byUID(t, a, "INBOX")); n != 0 {
		t.Fatalf("%d messages left in the inbox", n)
	}
}

// A message that takes the place of another in the same folder, as a draft
// saved again by another client does, is a new message, even with the same
// Message-ID, size and header: a message keeps its UID for as long as it
// stays in a folder that is not renumbered.
func TestAReplacedMessageInAFolderIsNew(t *testing.T) {
	_, a := open(t)
	draft := newEmail(1, "<draft@example.org>")
	apply(t, a, &Batch{Folders: inbox(), Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{draft}}}})
	old := byUID(t, a, "INBOX")[1].ID
	if err := a.SetSummary(context.Background(), old, []byte(`{"preview":"old text"}`)); err != nil {
		t.Fatal(err)
	}

	again := draft
	again.UID = 2
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Vanished: []uint32{1}, Added: []NewEmail{again}}}})
	now := byUID(t, a, "INBOX")
	if len(now) != 1 || now[2].ID == "" || now[2].ID == old {
		t.Fatalf("the inbox holds %v; the message saved again took the old one's id %s", now, old)
	}
	if got := emails(t, a, now[2].ID)[now[2].ID]; got.Summary != nil {
		t.Errorf("the new message has the old one's summary %q", got.Summary)
	}
}

// A message that turns up elsewhere is the one that left only if its header
// is the same: another message with the same Message-ID and size is new,
// and its header is the one kept.
func TestAMoveNeedsTheSameHeader(t *testing.T) {
	_, a := open(t)
	draft := newEmail(1, "<draft@example.org>")
	draft.Header = []byte("Message-ID: <draft@example.org>\r\nSubject: First try\r\n")
	apply(t, a, &Batch{Folders: inbox(), Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{draft}}}})
	old := byUID(t, a, "INBOX")[1].ID

	edited := draft
	edited.UID = 7
	edited.Header = []byte("Message-ID: <draft@example.org>\r\nSubject: Final try\r\n")
	apply(t, a, &Batch{Syncs: []FolderSync{
		{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Vanished: []uint32{1}},
		{Name: "Archive", UIDValidity: 1, SyncedUID: 7, Added: []NewEmail{edited}},
	}})
	id := byUID(t, a, "Archive")[7].ID
	if id == old {
		t.Fatal("a message with another header took over the id of the one that left")
	}
	if got := emails(t, a, id)[id]; string(got.Header) != string(edited.Header) {
		t.Errorf("the index has the header %q", got.Header)
	}
	if got := emails(t, a, old); len(got) != 0 {
		t.Errorf("the message that left is still in the index: %v", got)
	}
}

// A batch worked out before a client's change was recorded is refused
// whole, since it would undo the change; one worked out after is not.
func TestABatchFromBeforeAClientWriteIsRefused(t *testing.T) {
	_, a := open(t)
	ctx := context.Background()
	apply(t, a, &Batch{Folders: inbox(), Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@x>")}}}})
	id := byUID(t, a, "INBOX")[1].ID

	planned := a.Writes()
	if err := a.Record(ctx, &Written{Flags: []WrittenFlags{{ID: id, Flags: FlagSeen}}}); err != nil {
		t.Fatal(err)
	}
	before := state(t, a, TypeEmail)
	stale := &Batch{Writes: planned, Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2,
		Changed: []FlagChange{{UID: 1}}, Added: []NewEmail{newEmail(2, "<b@x>")}}}}
	if err := a.Apply(ctx, stale); !errors.Is(err, ErrOverlap) {
		t.Fatalf("a batch from before the client's change: %v", err)
	}
	if got := emails(t, a, id)[id].Flags; got != FlagSeen || state(t, a, TypeEmail) != before || len(byUID(t, a, "INBOX")) != 1 {
		t.Fatalf("the refused batch was written in part: flags %v", got)
	}

	stale.Writes = a.Writes()
	apply(t, a, stale)
	if got := emails(t, a, id)[id].Flags; got != 0 {
		t.Errorf("a batch from after the client's change was not written: flags %v", got)
	}
}
