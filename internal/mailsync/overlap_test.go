package mailsync

import (
	"context"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/store"
)

// A client changes a message through Kittiwake on the server first and
// then in the index. When that falls between a sweep's reading of the
// folder from the server and from the index, the sweep must not take the
// index being ahead for the server having changed back.
func TestAChangeDuringASweepIsKept(t *testing.T) {
	f := newFixture(t)
	f.srv.CreateFolder("Archive")
	one := f.srv.DeliverMessage("INBOX", message("<one@example.org>", "One"))
	two := f.srv.DeliverMessage("INBOX", message("<two@example.org>", "Two"))
	f.sweep(true)
	ctx := context.Background()
	read, moved := f.folder("INBOX")[one].ID, f.folder("INBOX")[two].ID
	archive := f.mailboxes()["Archive"]
	if archive.UIDValidity == 0 {
		t.Fatal("the archive has not been synced")
	}
	state, err := f.idx.State(ctx, store.TypeEmail)
	if err != nil {
		t.Fatal(err)
	}

	reads := map[string]int{}
	f.sync.betweenReads = func(folder string) {
		reads[folder]++
		if reads[folder] > 1 {
			return
		}
		switch folder {
		case "INBOX":
			f.srv.SetFlags("INBOX", one, imap.FlagSeen)
			if err := f.idx.Record(ctx, &store.Written{Flags: []store.WrittenFlags{{ID: read, Flags: store.FlagSeen}}}); err != nil {
				t.Error(err)
			}
		case "Archive":
			to := f.srv.Move("INBOX", "Archive", two)
			if err := f.idx.Record(ctx, &store.Written{Moves: []store.WrittenMove{{ID: moved, Mailbox: archive.ID, UIDValidity: archive.UIDValidity, UID: to[0]}}}); err != nil {
				t.Error(err)
			}
		}
	}
	f.sweep(true)
	f.sync.betweenReads = nil

	if reads["INBOX"] != 2 || reads["Archive"] != 2 {
		t.Errorf("folders were read %v times; each was changed once while being read, and wants reading twice", reads)
	}
	if got := f.email(read); got.Flags != store.FlagSeen {
		t.Errorf("the message a client marked as read has flags %v in the index", got.Flags)
	}
	if got := f.email(moved); got.MailboxID != archive.ID {
		t.Errorf("the message a client moved is in mailbox %s, not the archive", got.MailboxID)
	}
	changes, err := f.idx.Changes(ctx, store.TypeEmail, state, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes.Created)+len(changes.Destroyed) != 0 {
		t.Errorf("messages came or went in the index: %+v", changes)
	}

	// And the index agrees with the server: another sweep changes nothing.
	state, _ = f.idx.State(ctx, store.TypeEmail)
	f.sweep(true)
	if after, _ := f.idx.State(ctx, store.TypeEmail); after != state {
		t.Error("the next sweep found something to put right")
	}
}

// A folder that a client changes every time it is read is left for the
// next sweep, as it is, and asked for again.
func TestAFolderChangedOnEveryReadWaits(t *testing.T) {
	f := newFixture(t)
	uid := f.srv.DeliverMessage("INBOX", message("<one@example.org>", "One"))
	f.sweep(true)
	ctx := context.Background()
	id := f.folder("INBOX")[uid].ID

	reads := 0
	f.sync.betweenReads = func(folder string) {
		reads++
		flags, want := []imap.Flag{}, store.Flags(0)
		if reads%2 == 1 {
			flags, want = []imap.Flag{imap.FlagSeen}, store.FlagSeen
		}
		f.srv.SetFlags("INBOX", uid, flags...)
		if err := f.idx.Record(ctx, &store.Written{Flags: []store.WrittenFlags{{ID: id, Flags: want}}}); err != nil {
			t.Error(err)
		}
	}
	f.sweep(true)
	f.sync.betweenReads = nil
	if reads != planTries {
		t.Fatalf("the folder was read %d times, want %d", reads, planTries)
	}
	// The last change, the third, marked the message read.
	if got := f.email(id); got.Flags != store.FlagSeen {
		t.Errorf("flags %v in the index after the client's last change", got.Flags)
	}
	f.sync.dirtyMu.Lock()
	waiting := f.sync.dirty["INBOX"]
	f.sync.dirtyMu.Unlock()
	if !waiting {
		t.Error("the folder is not marked for the next sweep")
	}

	// Left alone, it is synced: a change made behind Kittiwake's back
	// reaches the index, though the folder's status says nothing new.
	f.srv.SetFlags("INBOX", uid, imap.FlagSeen, imap.FlagFlagged)
	f.sweep(false)
	if got := f.email(id); got.Flags != store.FlagSeen|store.FlagFlagged {
		t.Errorf("flags %v after the sweep that followed", got.Flags)
	}
}
