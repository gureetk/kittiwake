package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// columns returns the names of a table's columns.
func columns(t *testing.T, st *Store, table string) []string {
	t.Helper()
	rows, err := st.db.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

func count(t *testing.T, st *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An index made before the header and summary of a message had a table of
// their own is brought over with everything it held, and packed.
func TestOpenMovesWhatIsKeptOfAMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	key := NewKey()
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	ctx := context.Background()

	migrations = saved[:6]
	st, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.Account(ctx, "personal")
	if err != nil {
		t.Fatal(err)
	}
	apply(t, a, &Batch{Folders: inbox()})
	box := mailboxIDs(t, a)["INBOX"]
	// Enough of them, and large enough, that taking them out of the table
	// leaves pages empty.
	const n = 200
	padding := strings.Repeat("x", 2000)
	header := func(i int) []byte { return fmt.Appendf(nil, "Subject: message %d\r\nX-Padding: %s\r\n", i, padding) }
	summary := func(i int) []byte { return fmt.Appendf(nil, `{"preview":"text %d"}`, i) }
	err = st.write(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= n; i++ {
			id := fmt.Sprintf("e%04d", i)
			var sum any
			if i%2 == 0 {
				sum = st.seal.seal(summary(i), a.sealContext("emails.summary", id))
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO emails (account, id, mailbox, uid, thread, received, size, flags, keywords, header, summary)
				 VALUES (?, ?, ?, ?, ?, ?, ?, 0, '', ?, ?)`,
				a.key, id, box, i, "t"+id, t0.Unix(), 1000+i,
				st.seal.seal(header(i), a.sealContext("emails.header", id)), sum); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO changes (account, type, id, created, changed) VALUES (?, ?, ?, ?, ?)",
				a.key, TypeEmail, id, i, i); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	migrations = saved
	st, err = Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, err = st.Account(ctx, "personal")
	if err != nil {
		t.Fatal(err)
	}
	if got := columns(t, st, "emails"); slices.Contains(got, "header") || slices.Contains(got, "summary") {
		t.Errorf("emails still has the columns %v", got)
	}
	var ids []string
	for i := 1; i <= n; i++ {
		ids = append(ids, fmt.Sprintf("e%04d", i))
	}
	got := emails(t, a, ids...)
	if len(got) != n {
		t.Fatalf("%d messages after the move, want %d", len(got), n)
	}
	for i := 1; i <= n; i++ {
		e := got[fmt.Sprintf("e%04d", i)]
		if string(e.Header) != string(header(i)) {
			t.Fatalf("message %d: header %q", i, e.Header)
		}
		if want := summary(i); i%2 == 0 && string(e.Summary) != string(want) || i%2 == 1 && e.Summary != nil {
			t.Fatalf("message %d: summary %q", i, e.Summary)
		}
	}
	if free := count(t, st, "PRAGMA freelist_count"); free != 0 {
		t.Errorf("%d pages lie empty in the file after the move", free)
	}

	// And the index goes on from there as any other.
	if err := a.SetSummary(ctx, "e0001", []byte("later")); err != nil {
		t.Fatal(err)
	}
	if e := emails(t, a, "e0001")["e0001"]; string(e.Summary) != "later" {
		t.Errorf("summary %q after setting it", e.Summary)
	}
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: n, Added: []NewEmail{newEmail(n+1, "<new@x>")}}}})
	if got := count(t, st, "SELECT count(*) FROM email_content"); got != n+1 {
		t.Errorf("%d rows of content, want %d", got, n+1)
	}
}

// What is kept of a message goes when the message does, however it goes.
func TestContentGoesWithItsMessage(t *testing.T) {
	st, a := open(t)
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs: []FolderSync{
			{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<a@x>"), newEmail(2, "<b@x>")}},
			{Name: "Archive", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<c@x>"), newEmail(2, "<d@x>")}},
		},
	})
	content := func() int { return count(t, st, "SELECT count(*) FROM email_content") }
	if got := content(); got != 4 {
		t.Fatalf("%d rows of content for 4 messages", got)
	}
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Vanished: []uint32{1}}}})
	if got := content(); got != 3 {
		t.Errorf("%d rows of content after a message vanished, want 3", got)
	}
	record(t, a, &Written{Removed: []string{byUID(t, a, "INBOX")[2].ID}})
	if got := content(); got != 2 {
		t.Errorf("%d rows of content after a message was removed, want 2", got)
	}
	apply(t, a, &Batch{Folders: inbox()[:1]})
	if got := content(); got != 0 {
		t.Errorf("%d rows of content after the folder went, want 0", got)
	}
}

// The counts follow every change, though they are only worked out again
// when something has changed, and what a caller does with its answer is
// its own affair.
func TestCountsAreKeptUntilSomethingChanges(t *testing.T) {
	st, a := open(t)
	ctx := context.Background()
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Added: []NewEmail{newEmail(1, "<a@x>"), newEmail(2, "<b@x>")}}},
	})
	ids := mailboxIDs(t, a)
	in, archive := ids["INBOX"], ids["Archive"]
	counts := func() map[string]Counts {
		t.Helper()
		_, counts, _, err := a.MailboxCounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return counts
	}
	want := func(what string, box string, c Counts) {
		t.Helper()
		if got := counts()[box]; got != c {
			t.Errorf("%s: counts %+v, want %+v", what, got, c)
		}
	}
	want("at first", in, Counts{Emails: 2, Unread: 2, Threads: 2, UnreadThreads: 2})

	// Asked again with nothing changed, the index does not count again:
	// it could not, with a column the counting names gone for the moment.
	if _, err := st.db.Exec("ALTER TABLE emails RENAME COLUMN thread TO elsewhere"); err != nil {
		t.Fatal(err)
	}
	got := counts()
	if got[in] != (Counts{Emails: 2, Unread: 2, Threads: 2, UnreadThreads: 2}) {
		t.Errorf("asked again: %+v", got[in])
	}
	if _, err := st.db.Exec("ALTER TABLE emails RENAME COLUMN elsewhere TO thread"); err != nil {
		t.Fatal(err)
	}
	got[in] = Counts{Emails: 99}
	delete(got, archive)
	want("after a caller changed its answer", in, Counts{Emails: 2, Unread: 2, Threads: 2, UnreadThreads: 2})

	uids := byUID(t, a, "INBOX")
	record(t, a, &Written{Flags: []WrittenFlags{{ID: uids[1].ID, Flags: FlagSeen}}})
	want("after a message was read", in, Counts{Emails: 2, Unread: 1, Threads: 2, UnreadThreads: 1})

	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "Archive", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<c@x>")}}}})
	want("after a message arrived elsewhere", in, Counts{Emails: 2, Unread: 1, Threads: 2, UnreadThreads: 1})
	want("after a message arrived", archive, Counts{Emails: 1, Unread: 1, Threads: 1, UnreadThreads: 1})

	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 2, Vanished: []uint32{2}}}})
	want("after a message vanished", in, Counts{Emails: 1, Unread: 0, Threads: 1, UnreadThreads: 0})

	other, err := st.Account(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, counts, _, err := other.MailboxCounts(ctx); err != nil || len(counts) != 0 {
		t.Errorf("another account's counts: %v, %v", counts, err)
	}
}

// plan returns how SQLite means to run a statement.
func plan(t *testing.T, st *Store, query string, args ...any) string {
	t.Helper()
	rows, err := st.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var (
			id, parent, unused int
			detail             string
		)
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(steps, "\n")
}

// What every write and every look at the mailboxes runs must not read the
// whole of a table that grows with the mailbox, or a large mailbox makes
// every call slow. The clock is a poor witness in a test, so the test asks
// SQLite how it means to go about each.
func TestTheBusyStatementsUseTheirIndexes(t *testing.T) {
	st, _ := open(t)
	for _, c := range []struct {
		what, query, index string
		args               []any
	}{
		{"finding the destroyed objects to forget", pruneFind, "changes_destroyed", []any{1, TypeEmail, 10}},
		{"forgetting them", pruneForget, "changes_destroyed", []any{1, TypeEmail, 10}},
		{"counting", countsQuery, "COVERING INDEX emails_for_counts", []any{1, 9}},
	} {
		got := plan(t, st, c.query, c.args...)
		if !strings.Contains(got, c.index) {
			t.Errorf("%s does not use %s:\n%s", c.what, c.index, got)
		}
		if strings.Contains(got, "SCAN changes") || strings.Contains(got, "SCAN emails") {
			t.Errorf("%s reads a whole table:\n%s", c.what, got)
		}
	}
}

// Several writers at once wait for each other. A write reads before it
// writes, and SQLite refuses a transaction that began by reading and wants
// to write after another has written, unless it said at its start that it
// would write.
func TestWritersWaitForEachOther(t *testing.T) {
	st, a := open(t)
	ctx := context.Background()
	const writers, rounds = 6, 25
	var folders []FolderInfo
	for w := range writers {
		folders = append(folders, FolderInfo{Name: fmt.Sprintf("Folder%d", w), Selectable: true})
	}
	apply(t, a, &Batch{Folders: folders})

	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("Folder%d", w)
			for uid := uint32(1); uid <= rounds; uid++ {
				err := a.Apply(ctx, &Batch{Syncs: []FolderSync{{
					Name: name, UIDValidity: 1, SyncedUID: uid,
					Added: []NewEmail{newEmail(uid, fmt.Sprintf("<%d.%d@x>", w, uid))},
				}}})
				if err != nil {
					errs <- fmt.Errorf("adding: %w", err)
					return
				}
				_, uids, err := a.Folder(ctx, name)
				if err != nil {
					errs <- err
					return
				}
				id := uids[uid].ID
				if err := a.Record(ctx, &Written{Flags: []WrittenFlags{{ID: id, Flags: FlagSeen}}}); err != nil {
					errs <- fmt.Errorf("recording: %w", err)
					return
				}
				if err := a.SetSummary(ctx, id, []byte("summary")); err != nil {
					errs <- fmt.Errorf("summary: %w", err)
					return
				}
				if _, err := a.AddSubmission(ctx, Submission{Identity: "i", Email: id, Thread: "t"}); err != nil {
					errs <- fmt.Errorf("submission: %w", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := count(t, st, "SELECT count(*) FROM emails WHERE flags = ?", FlagSeen); got != writers*rounds {
		t.Errorf("%d messages written and read, want %d", got, writers*rounds)
	}
	if got := count(t, st, "SELECT count(*) FROM email_content WHERE summary IS NOT NULL"); got != writers*rounds {
		t.Errorf("%d summaries, want %d", got, writers*rounds)
	}
}
