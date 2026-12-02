package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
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
// when a message or a mailbox has changed, and what a caller does with its
// answer is its own affair.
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
	// Nor after a write that leaves messages and mailboxes alone.
	if _, err := a.AddIdentity(ctx, Identity{Name: "Someone", Email: "someone@example.org"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddSubmission(ctx, Submission{Identity: "i", Email: "e", Thread: "t"}); err != nil {
		t.Fatal(err)
	}
	if got := counts(); got[in] != (Counts{Emails: 2, Unread: 2, Threads: 2, UnreadThreads: 2}) {
		t.Errorf("asked after an identity and a submission were added: %+v", got[in])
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
		{"finding the mailboxes of threads", threadMailboxes, "emails_by_thread", []any{1, `["t1","t2"]`}},
		{"reading threads", threadsQuery, "emails_by_thread (account=? AND thread=?)", []any{1, `["t1","t2"]`}},
		{"finding the threads of messages", threadsOfQuery, "PRIMARY KEY (account=? AND id=?)", []any{1, `["e1","e2"]`}},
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

// A page of changes reads the log in the order of an index, the objects
// created since by changes_by_creation and the others by
// changes_by_position, and sorts nothing, so that it stops as soon as the
// page is full however far behind the client is.
func TestAPageOfChangesSortsNothing(t *testing.T) {
	st, _ := open(t)
	for _, c := range []struct {
		what, query, index string
		args               []any
	}{
		{"the objects created since", changesCreated, "USING INDEX changes_by_creation (account=? AND type=? AND created>?)", []any{1, TypeEmail, 10}},
		{"the others", changesChanged, "USING INDEX changes_by_position (account=? AND type=? AND changed>? AND changed<?)", []any{1, TypeEmail, 10, 20}},
	} {
		got := plan(t, st, c.query, c.args...)
		if !strings.Contains(got, c.index) {
			t.Errorf("%s are not read %s:\n%s", c.what, c.index, got)
		}
		if strings.Contains(got, "TEMP B-TREE") || strings.Contains(got, "SCAN") {
			t.Errorf("%s are read whole or sorted:\n%s", c.what, got)
		}
	}
}

// The first page of a mailbox, newest first, which every client asks for
// all day, is read from the index of a folder by date, and needs no sort
// of the whole folder before its first rows come. SQLite sorts only the
// messages received in the same second among themselves, which the index
// holds in the opposite order by id. Without threads, the index alone has
// all the page needs. Counting reads an index and not the table.
func TestTheInboxQueryUsesItsIndex(t *testing.T) {
	st, a := open(t)
	for _, collapse := range []bool{false, true} {
		sel, err := a.selectFor(Query{Filter: Condition{InMailbox: "m1"}, CollapseThreads: collapse})
		if err != nil {
			t.Fatal(err)
		}
		query, args, index := sel.query, sel.args, "USING INDEX emails_by_received (account=? AND mailbox=?)"
		if !collapse {
			query, args, index = sel.windowQuery(), append(args, 50, 0), "USING COVERING INDEX emails_by_received (account=? AND mailbox=?)"
		}
		got := plan(t, st, query, args...)
		if !strings.Contains(got, index) {
			t.Errorf("collapsed %v: the page is not read from emails_by_received:\n%s", collapse, got)
		}
		if strings.Contains(got, "SCAN") || strings.Contains(got, "TEMP B-TREE FOR ORDER BY") {
			t.Errorf("collapsed %v: the page reads or sorts the whole folder:\n%s", collapse, got)
		}
		got = plan(t, st, sel.countQuery(collapse), sel.args...)
		if got != "SEARCH emails USING COVERING INDEX emails_for_counts (account=? AND mailbox=?)" {
			t.Errorf("collapsed %v: counting does not read emails_for_counts alone:\n%s", collapse, got)
		}
	}
}

// What the plan promises, SQLite does: the first page of a large folder
// takes a small part of the steps that listing the whole folder takes,
// collapsed into threads or not.
func TestTheFirstPageOfTheInboxStopsEarly(t *testing.T) {
	st, a := open(t)
	ctx := context.Background()
	const n, page = 1500, 50
	var added []NewEmail
	for i := range n {
		e := newEmail(uint32(i+1), fmt.Sprintf("<%d@example.org>", i))
		e.Received = t0.Add(time.Duration(i/2) * time.Minute) // two at a time
		if i%3 != 0 {
			e.References = []string{fmt.Sprintf("<%d@example.org>", i-i%3)}
		}
		added = append(added, e)
	}
	apply(t, a, &Batch{Folders: inbox(), Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: n, Added: added}}})

	var vm, full int
	traceReads(t, st, sqlite3.TRACE_PROFILE, func(stmt *sqlite3.Stmt, _ string) {
		vm += stmt.Status(sqlite3.STMTSTATUS_VM_STEP, false)
		full += stmt.Status(sqlite3.STMTSTATUS_FULLSCAN_STEP, false)
	})
	steps := func(read func() error) (int, int) {
		t.Helper()
		vm, full = 0, 0
		if err := read(); err != nil {
			t.Fatal(err)
		}
		return vm, full
	}
	for _, collapse := range []bool{false, true} {
		q := Query{Filter: Condition{InMailbox: mailboxIDs(t, a)["INBOX"]}, CollapseThreads: collapse}
		all, _ := steps(func() error { _, _, err := a.Query(ctx, q); return err })
		paged, scanned := steps(func() error {
			w, _, err := a.QueryWindow(ctx, q, 0, page, false)
			if err == nil && len(w.IDs) != page {
				err = fmt.Errorf("%d ids", len(w.IDs))
			}
			return err
		})
		if all == 0 {
			t.Fatal("the trace saw no statement")
		}
		if scanned != 0 {
			t.Errorf("collapsed %v: %d steps of a full scan", collapse, scanned)
		}
		if paged*4 > all {
			t.Errorf("collapsed %v: the first page took %d steps, the whole folder %d", collapse, paged, all)
		}
	}
}

// traceReads has SQLite report to fn each statement that reads the index,
// as the trace event mask says, with its text. The pool keeps one
// connection open for as long as the index is; it is left room for one
// more, through which every read then goes, and the trace is set on that.
func traceReads(t *testing.T, st *Store, mask sqlite3.TraceEvent, fn func(stmt *sqlite3.Stmt, sql string)) {
	t.Helper()
	ctx := context.Background()
	st.db.SetMaxOpenConns(2)
	c, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.Raw(func(dc any) error {
		return dc.(interface{ Raw() *sqlite3.Conn }).Raw().Trace(mask, func(_ sqlite3.TraceEvent, arg1, _ any) error {
			if stmt, ok := arg1.(*sqlite3.Stmt); ok {
				fn(stmt, stmt.SQL())
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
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

// Callers that ask for the counts while they are being worked out wait for
// them and count nothing themselves. Each is told when it waits, which is
// when its context is asked whether it is done.
func TestCallersTogetherCountOnce(t *testing.T) {
	st, _ := open(t)
	const callers = 5
	var (
		mu     sync.Mutex
		worked int
	)
	arrived := make(chan struct{}, 2*callers)
	release := make(chan struct{})
	work := func() (map[string]Counts, error) {
		mu.Lock()
		worked++
		first := worked == 1
		mu.Unlock()
		arrived <- struct{}{}
		if first {
			<-release
		}
		return map[string]Counts{"m1": {Emails: 1}}, nil
	}
	results := make(chan map[string]Counts, callers)
	errs := make(chan error, callers)
	for range callers {
		go func() {
			ctx := waitWatch{Context: context.Background(), waiting: arrived}
			counts, err := st.shareCounts(ctx, 1, 7, work)
			results <- counts
			errs <- err
		}()
	}
	// Every caller either works or waits before the first one finishes.
	for range callers {
		<-arrived
	}
	close(release)
	for range callers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if got := <-results; got["m1"].Emails != 1 {
			t.Errorf("a caller was told %v", got)
		}
	}
	if worked != 1 {
		t.Errorf("the counts were worked out %d times", worked)
	}
	// And a caller that comes later is given them as kept.
	if _, err := st.shareCounts(context.Background(), 1, 7, work); err != nil || worked != 1 {
		t.Errorf("worked out %d times after a later call (%v)", worked, err)
	}
	// A caller that read the index before the counts kept works its own
	// out and leaves those kept as they are.
	older := func() (map[string]Counts, error) { return map[string]Counts{"m1": {Emails: 9}}, nil }
	if got, err := st.shareCounts(context.Background(), 1, 6, older); err != nil || got["m1"].Emails != 9 {
		t.Errorf("a caller from before was told %v (%v)", got, err)
	}
	if got, err := st.shareCounts(context.Background(), 1, 7, work); err != nil || got["m1"].Emails != 1 || worked != 1 {
		t.Errorf("after a caller from before: %v, worked out %d times (%v)", got, worked, err)
	}
}

// Counts that could not be worked out are not kept, and the next caller
// tries again instead of waiting for them.
func TestCountsThatFailedAreTriedAgain(t *testing.T) {
	st, _ := open(t)
	failed := errors.New("no counts")
	if _, err := st.shareCounts(context.Background(), 1, 3, func() (map[string]Counts, error) { return nil, failed }); err != failed {
		t.Fatalf("got %v, want the failure", err)
	}
	// A caller that waited would give up at once.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := st.shareCounts(ctx, 1, 3, func() (map[string]Counts, error) { return map[string]Counts{"m1": {Emails: 2}}, nil })
	if err != nil || got["m1"].Emails != 2 {
		t.Errorf("trying again: %v, %v", got, err)
	}

	// Nor does a caller that waited for them.
	arrived := make(chan struct{}, 4)
	release := make(chan struct{})
	first, waited := make(chan error), make(chan error)
	go func() {
		_, err := st.shareCounts(context.Background(), 1, 4, func() (map[string]Counts, error) {
			arrived <- struct{}{}
			<-release
			return nil, failed
		})
		first <- err
	}()
	<-arrived
	go func() {
		ctx := waitWatch{Context: context.Background(), waiting: arrived}
		got, err := st.shareCounts(ctx, 1, 4, func() (map[string]Counts, error) { return map[string]Counts{"m1": {Emails: 4}}, nil })
		if err == nil && got["m1"].Emails != 4 {
			err = fmt.Errorf("told %v", got)
		}
		waited <- err
	}()
	<-arrived // the second caller waits
	close(release)
	if err := <-first; err != failed {
		t.Errorf("the first caller: %v, want the failure", err)
	}
	if err := <-waited; err != nil {
		t.Errorf("the caller that waited: %v", err)
	}
}

// waitWatch is a context that reports each time it is asked whether it is
// done.
type waitWatch struct {
	context.Context
	waiting chan<- struct{}
}

func (w waitWatch) Done() <-chan struct{} {
	w.waiting <- struct{}{}
	return w.Context.Done()
}
