package store

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkAtSize times what clients and syncs ask of the index all day,
// against an index the size of a well-used mailbox. The tests work with a
// handful of messages, where everything is fast; this is where it shows
// that something reads more than it should. Run it with
//
//	go test -run '^$' -bench AtSize ./internal/store/
func BenchmarkAtSize(b *testing.B) {
	const (
		messages = 20000
		folders  = 10
		batch    = 500
	)
	st, err := Open(filepath.Join(b.TempDir(), "index.db"), NewKey())
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	a, err := st.Account(ctx, "personal")
	if err != nil {
		b.Fatal(err)
	}
	name := func(i int) string {
		if i%folders < 4 { // four messages in ten are in the inbox
			return "INBOX"
		}
		return fmt.Sprintf("Folder%d", i%folders)
	}
	list := []FolderInfo{{Name: "INBOX", Role: "inbox", Selectable: true}}
	for i := 4; i < folders; i++ {
		list = append(list, FolderInfo{Name: name(i), Selectable: true})
	}
	if err := a.Apply(ctx, &Batch{Folders: list}); err != nil {
		b.Fatal(err)
	}
	// Where a client stands that signed in before the first sync.
	start, err := a.State(ctx, TypeEmail)
	if err != nil {
		b.Fatal(err)
	}
	header := make([]byte, 1500) // about what is kept of a message
	uid := make(map[string]uint32)
	// addBatch brings in the messages from the done-th on, as a first sync
	// does.
	addBatch := func(done int) error {
		added := make(map[string][]NewEmail)
		for i := done; i < done+batch; i++ {
			rand.Read(header)
			folder := name(i)
			uid[folder]++
			e := NewEmail{
				UID: uid[folder], Received: t0.Add(time.Duration(i) * time.Minute), Size: int64(2000 + i%5000),
				Flags: Flags(i % 4), MessageID: fmt.Sprintf("<%d@example.org>", i), Header: header,
			}
			if i%3 != 0 { // conversations of three
				e.References = []string{fmt.Sprintf("<%d@example.org>", i-i%3)}
			}
			added[folder] = append(added[folder], e)
		}
		var syncs []FolderSync
		for folder, list := range added {
			syncs = append(syncs, FolderSync{Name: folder, UIDValidity: 1, SyncedUID: uid[folder], Added: list})
		}
		return a.Apply(ctx, &Batch{Syncs: syncs})
	}
	for done := 0; done < messages; done += batch {
		if err := addBatch(done); err != nil {
			b.Fatal(err)
		}
	}
	boxes, err := a.Mailboxes(ctx)
	if err != nil {
		b.Fatal(err)
	}
	var inbox string
	for _, m := range boxes {
		if m.Role == "inbox" {
			inbox = m.ID
		}
	}
	ids, _, err := a.Query(ctx, Query{Filter: Condition{InMailbox: inbox}})
	if err != nil {
		b.Fatal(err)
	}

	run := func(what string, fn func(i int) error) {
		b.Run(what, func(b *testing.B) {
			for i := 0; b.Loop(); i++ {
				if err := fn(i); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	run("Mailboxes", func(int) error { _, err := a.Mailboxes(ctx); return err })
	run("MailboxCounts", func(int) error { _, _, _, err := a.MailboxCounts(ctx); return err })
	run("MailboxCountsAfterAChange", func(int) error {
		st.mu.Lock()
		clear(st.counts)
		st.mu.Unlock()
		_, _, _, err := a.MailboxCounts(ctx)
		return err
	})
	run("QueryInbox", func(int) error {
		_, _, err := a.Query(ctx, Query{Filter: Condition{InMailbox: inbox}, CollapseThreads: true})
		return err
	})
	// The first page of the inbox, as a client asks for it, with and
	// without threads collapsed and the total.
	for _, collapse := range []bool{false, true} {
		for _, total := range []bool{false, true} {
			what := "QueryInboxPage"
			if collapse {
				what += "Threads"
			}
			if total {
				what += "WithTotal"
			}
			run(what, func(int) error {
				_, _, err := a.QueryWindow(ctx, Query{Filter: Condition{InMailbox: inbox}, CollapseThreads: collapse}, 0, 50, total)
				return err
			})
		}
	}
	run("Emails50", func(i int) error {
		from := i * 50 % (len(ids) - 50)
		_, _, err := a.Emails(ctx, ids[from:from+50])
		return err
	})
	// The threads of a page of the inbox, as Thread/get and
	// Email/queryChanges with threads collapsed ask.
	page, _, err := a.Emails(ctx, ids[:50])
	if err != nil {
		b.Fatal(err)
	}
	var threads []string
	for _, e := range page {
		threads = append(threads, e.ThreadID)
	}
	run("Threads50", func(int) error { _, _, err := a.Threads(ctx, threads); return err })
	run("Folder", func(int) error { _, _, err := a.Folder(ctx, "INBOX"); return err })
	// A client that signed in before the first sync catches up, 500
	// changes at a time: the first page, and every page.
	run("ChangesFirstPage", func(int) error {
		ch, err := a.Changes(ctx, TypeEmail, start, 500)
		if err == nil && len(ch.Created) != 500 {
			err = fmt.Errorf("%d created", len(ch.Created))
		}
		return err
	})
	run("ChangesAllPages", func(int) error {
		since, n := start, 0
		for {
			ch, err := a.Changes(ctx, TypeEmail, since, 500)
			if err != nil {
				return err
			}
			n += len(ch.Created)
			if since = ch.NewState; !ch.HasMore {
				break
			}
		}
		if n != messages {
			return fmt.Errorf("%d created", n)
		}
		return nil
	})
	// After a change to something the counts do not depend on, and with
	// several clients asking at once after a change.
	run("MailboxCountsAfterASubmission", func(int) error {
		if _, err := a.AddSubmission(ctx, Submission{Identity: "i", Email: ids[0], Thread: "t"}); err != nil {
			return err
		}
		_, _, _, err := a.MailboxCounts(ctx)
		return err
	})
	run("MailboxCountsAfterAChangeFourAtOnce", func(int) error {
		st.mu.Lock()
		clear(st.counts)
		st.mu.Unlock()
		errs := make(chan error, 4)
		for range 4 {
			go func() { _, _, _, err := a.MailboxCounts(ctx); errs <- err }()
		}
		for range 4 {
			if err := <-errs; err != nil {
				return err
			}
		}
		return nil
	})
	run("RecordFlags", func(i int) error {
		return a.Record(ctx, &Written{Flags: []WrittenFlags{{ID: ids[i%len(ids)], Flags: Flags(i % 16)}}})
	})
	run("SyncWithNothingNew", func(int) error {
		return a.Apply(ctx, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: uid["INBOX"]}}})
	})
	// Last, since it adds to the index: a batch of a first sync.
	run("SyncBatchOfNew", func(i int) error { return addBatch(messages + i*batch) })
}
