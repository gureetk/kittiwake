package mailsync

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/imaptest"
	"github.com/gureetk/kittiwake/internal/store"
)

const patience = 10 * time.Second

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	t    *testing.T
	srv  *imaptest.Server
	idx  *store.Account
	sync *Syncer
	logs *logBuffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv := imaptest.NewServer(t, imaptest.WithCaps(imap.CapListExtended, imap.CapSpecialUse))
	st, err := store.Open(filepath.Join(t.TempDir(), "index.db"), store.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	idx, err := st.Account(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r, err := imapread.New(imapread.Options{
		Account: "test", Addr: srv.Addr(), Username: imaptest.Username,
		Password:  func() (string, error) { return imaptest.Password, nil },
		Logger:    logger,
		TLSConfig: srv.TLSConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	s, err := New(Options{Account: "test", Index: idx, Reader: r, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, srv: srv, idx: idx, sync: s, logs: logs}
}

func (f *fixture) sweep(full bool) {
	f.t.Helper()
	if err := f.sync.Sweep(context.Background(), full); err != nil {
		f.t.Fatal(err)
	}
}

// folder returns the indexed messages of a folder by UID.
func (f *fixture) folder(name string) map[uint32]store.Indexed {
	f.t.Helper()
	_, uids, err := f.idx.Folder(context.Background(), name)
	if err != nil {
		f.t.Fatal(err)
	}
	return uids
}

func (f *fixture) mailboxes() map[string]store.Mailbox {
	f.t.Helper()
	list, _, _, err := f.idx.Mailboxes(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	out := make(map[string]store.Mailbox)
	for _, m := range list {
		out[m.Name] = m
	}
	return out
}

func (f *fixture) email(id string) store.Email {
	f.t.Helper()
	list, _, err := f.idx.Emails(context.Background(), []string{id})
	if err != nil || len(list) != 1 {
		f.t.Fatalf("message %s: %v, %v", id, list, err)
	}
	return list[0]
}

func message(id, subject string, refs ...string) string {
	m := "From: Alice <alice@example.org>\r\nTo: User <user@example.org>\r\n" +
		"Subject: " + subject + "\r\nMessage-ID: " + id + "\r\nDate: Tue, 3 Nov 2026 10:00:00 +0100\r\n"
	if len(refs) > 0 {
		m += "References: " + strings.Join(refs, " ") + "\r\nIn-Reply-To: " + refs[len(refs)-1] + "\r\n"
	}
	return m + "\r\nSome text that the index does not keep.\r\n"
}

func TestFirstSweep(t *testing.T) {
	f := newFixture(t)
	f.srv.CreateSpecialFolder("Sent", imap.MailboxAttrSent)
	f.srv.CreateFolder("Trash")
	f.srv.CreateFolder("Projects")
	first := f.srv.DeliverMessage("INBOX", message("<a@example.org>", "Lunch?"))
	reply := f.srv.DeliverMessage("Sent", message("<b@example.org>", "Re: Lunch?", "<a@example.org>"))
	f.srv.SetFlags("Sent", reply, imap.FlagSeen, "$Forwarded")
	f.sweep(true)

	boxes := f.mailboxes()
	roles := map[string]string{"INBOX": "inbox", "Sent": "sent", "Trash": "trash", "Projects": ""}
	for name, role := range roles {
		b, ok := boxes[name]
		if !ok {
			t.Fatalf("no mailbox for %s", name)
		}
		if b.Role != role || !b.Selectable || b.UIDValidity == 0 {
			t.Errorf("%s: %+v, want role %q", name, b, role)
		}
	}
	inbox, sent := f.folder("INBOX"), f.folder("Sent")
	if len(inbox) != 1 || len(sent) != 1 {
		t.Fatalf("inbox %v, sent %v", inbox, sent)
	}
	a, b := f.email(inbox[first].ID), f.email(sent[reply].ID)
	if a.ThreadID != b.ThreadID {
		t.Error("a reply in another folder is in another thread")
	}
	if b.Flags != store.FlagSeen || !slices.Equal(b.Keywords, []string{"$forwarded"}) {
		t.Errorf("flags %b, keywords %q", b.Flags, b.Keywords)
	}
	if !strings.Contains(string(a.Header), "Subject: Lunch?") || strings.Contains(string(a.Header), "Some text") {
		t.Errorf("header %q", a.Header)
	}
	if want := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC); !a.Sent.Equal(want) {
		t.Errorf("sent %s, want %s", a.Sent, want)
	}
	if a.Size != int64(len(message("<a@example.org>", "Lunch?"))) || a.Received.IsZero() {
		t.Errorf("size %d, received %s", a.Size, a.Received)
	}

	if !strings.Contains(f.logs.String(), `msg="index ready" account=test folders=4 messages=2`) {
		t.Errorf("no word that the index is ready:\n%s", f.logs)
	}
	f.sweep(true)
	if n := strings.Count(f.logs.String(), "index ready"); n != 1 {
		t.Errorf("the index was said to be ready %d times", n)
	}

	// The log names no subject, address or Message-ID.
	for _, private := range []string{"Lunch", "alice", "a@example.org", "Some text"} {
		if strings.Contains(f.logs.String(), private) {
			t.Errorf("the log contains %q:\n%s", private, f.logs)
		}
	}
}

// A sweep looks only at folders whose status has changed.
func TestSweepSkipsUnchangedFolders(t *testing.T) {
	f := newFixture(t)
	f.srv.CreateFolder("Archive")
	f.srv.Deliver("INBOX")
	f.sweep(true)

	examines := func(folder string) int {
		return len(regexp.MustCompile(`(?m)^T[0-9]+ EXAMINE "?`+folder+`"?\r?$`).FindAllString(f.srv.Transcript(), -1))
	}
	inbox, archive := examines("INBOX"), examines("Archive")
	if inbox == 0 || archive == 0 {
		t.Fatal("the full sweep did not open every folder")
	}
	f.sweep(false)
	if examines("INBOX") != inbox || examines("Archive") != archive {
		t.Fatal("an unchanged folder was opened")
	}

	uid := f.srv.Deliver("INBOX")
	f.sweep(false)
	if examines("INBOX") == inbox || examines("Archive") != archive {
		t.Fatal("after new mail in the inbox, the archive was opened or the inbox was not")
	}
	if _, ok := f.folder("INBOX")[uid]; !ok {
		t.Fatal("the new message was not indexed")
	}
}

func TestFlagChanges(t *testing.T) {
	f := newFixture(t)
	uid := f.srv.Deliver("INBOX")
	f.sweep(true)
	id := f.folder("INBOX")[uid].ID

	// Reading a message changes the folder's count of unseen messages, so
	// an ordinary sweep notices.
	f.srv.SetFlags("INBOX", uid, imap.FlagSeen)
	f.sweep(false)
	if got := f.email(id).Flags; got != store.FlagSeen {
		t.Fatalf("flags %b after the message was read", got)
	}

	// Flagging it changes nothing a folder's status shows, so only a full
	// sweep notices,
	f.srv.SetFlags("INBOX", uid, imap.FlagSeen, imap.FlagFlagged)
	f.sweep(false)
	if got := f.email(id).Flags; got != store.FlagSeen {
		t.Fatalf("flags %b; an ordinary sweep was not expected to notice", got)
	}
	f.sweep(true)
	if got := f.email(id).Flags; got != store.FlagSeen|store.FlagFlagged {
		t.Fatalf("flags %b after the message was flagged", got)
	}

	// or one asked to look at the folder, as when the watcher has heard of
	// a change there.
	f.srv.SetFlags("INBOX", uid, imap.FlagSeen)
	f.sync.TriggerFolder("INBOX")
	f.sweep(false)
	if got := f.email(id).Flags; got != store.FlagSeen {
		t.Fatalf("flags %b after a sweep asked to look at the folder", got)
	}
}

// A message that another client marks \Deleted leaves the index.
func TestDeletedFlag(t *testing.T) {
	f := newFixture(t)
	keep, drop := f.srv.Deliver("INBOX"), f.srv.Deliver("INBOX")
	f.sweep(true)
	f.srv.SetFlags("INBOX", drop, imap.FlagDeleted)
	f.sweep(true)
	got := f.folder("INBOX")
	if _, ok := got[drop]; ok || len(got) != 1 {
		t.Fatalf("index holds %v, want only %d", got, keep)
	}
}

// Moves, renames and renumbering by others keep the ids.
func TestMovesKeepIDs(t *testing.T) {
	f := newFixture(t)
	f.srv.CreateFolder("Archive")
	a := f.srv.DeliverMessage("INBOX", message("<a@x>", "one"))
	b := f.srv.DeliverMessage("INBOX", message("<b@x>", "two"))
	f.srv.Deliver("INBOX")
	f.sweep(true)
	ids := f.folder("INBOX")
	idA, idB := ids[a].ID, ids[b].ID

	moved := f.srv.Move("INBOX", "Archive", a, b)
	f.sweep(false)
	archive := f.folder("Archive")
	if archive[moved[0]].ID != idA || archive[moved[1]].ID != idB {
		t.Fatalf("after a move: %v, want %s and %s", archive, idA, idB)
	}
	if len(f.folder("INBOX")) != 1 {
		t.Fatal("the moved messages are still in the inbox")
	}

	f.srv.RenameFolder("Archive", "Old")
	f.sweep(false)
	old := f.folder("Old")
	if old[moved[0]].ID != idA || old[moved[1]].ID != idB {
		t.Fatalf("after a rename: %v", old)
	}
	if _, ok := f.mailboxes()["Archive"]; ok {
		t.Fatal("the old name is still a mailbox")
	}

	// The server rebuilds the folder: same messages, new UIDs, a new
	// UIDVALIDITY.
	f.srv.ReplaceFolder("Old")
	f.srv.DeliverMessage("Old", message("<a@x>", "one"))
	f.srv.DeliverMessage("Old", message("<b@x>", "two"))
	f.sweep(false)
	var got []string
	for _, e := range f.folder("Old") {
		got = append(got, e.ID)
	}
	slices.Sort(got)
	want := []string{idA, idB}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("after renumbering: %v, want %v", got, want)
	}
}

// A first sweep of a large folder is written in chunks, and a large move
// still keeps its ids.
func TestChunks(t *testing.T) {
	f := newFixture(t)
	f.sync.chunk = 4
	f.srv.CreateFolder("Archive")
	var uids []uint32
	for i := range 11 {
		uids = append(uids, f.srv.DeliverMessage("INBOX", message(fmt.Sprintf("<%d@x>", i), "n")))
	}
	before, err := f.idx.State(context.Background(), store.TypeEmail)
	if err != nil {
		t.Fatal(err)
	}
	f.sweep(true)
	ids := f.folder("INBOX")
	if len(ids) != 11 {
		t.Fatalf("%d indexed, want 11", len(ids))
	}
	c, err := f.idx.Changes(context.Background(), store.TypeEmail, before, 0)
	if err != nil || len(c.Created) != 11 {
		t.Fatalf("changes %+v, %v", c, err)
	}

	// Move most of them, while new mail arrives in the archive as well.
	moved := f.srv.Move("INBOX", "Archive", uids[:9]...)
	for i := range 5 {
		f.srv.DeliverMessage("Archive", message(fmt.Sprintf("<new%d@x>", i), "n"))
	}
	f.sweep(false)
	archive := f.folder("Archive")
	if len(archive) != 14 {
		t.Fatalf("%d in the archive, want 14", len(archive))
	}
	for i, uid := range moved {
		if archive[uid].ID != ids[uids[i]].ID {
			t.Fatalf("message %d changed id in a large move", i)
		}
	}
}

// Trigger starts a sweep soon, and Run stops with its context.
func TestRun(t *testing.T) {
	f := newFixture(t)
	f.sync.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.sync.Run(ctx)
		close(done)
	}()
	waitFor(t, func() bool { return len(f.mailboxes()) == 1 })

	uid := f.srv.Deliver("INBOX")
	f.sync.Trigger()
	waitFor(t, func() bool { _, ok := f.folder("INBOX")[uid]; return ok })

	cancel()
	select {
	case <-done:
	case <-time.After(patience):
		t.Fatal("Run did not stop")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("gave up waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A folder list without an inbox is not believed, so a confused server
// cannot empty the index.
func TestListWithoutAnInbox(t *testing.T) {
	f := newFixture(t)
	uid := f.srv.Deliver("INBOX")
	f.sweep(true)
	f.srv.HideFromList("INBOX", true)
	if err := f.sync.Sweep(context.Background(), true); err == nil {
		t.Fatal("a folder list without an inbox was accepted")
	}
	if _, ok := f.folder("INBOX")[uid]; !ok {
		t.Fatal("the inbox was emptied")
	}
}

// SyncFolders brings the folders asked for up to date at once, and leaves
// the others alone.
func TestSyncFolders(t *testing.T) {
	f := newFixture(t)
	f.srv.CreateFolder("Drafts")
	f.sweep(true)
	draft := f.srv.Deliver("Drafts")
	other := f.srv.Deliver("INBOX")
	if err := f.sync.SyncFolders(context.Background(), "Drafts", "Nowhere"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.folder("Drafts")[draft]; !ok {
		t.Error("the new draft is not in the index")
	}
	if _, ok := f.folder("INBOX")[other]; ok {
		t.Error("a folder not asked for was synced")
	}
}
