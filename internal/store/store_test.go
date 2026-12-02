package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// open makes a new index in a temporary directory and returns it with the
// part for one account.
func open(t *testing.T) (*Store, *Account) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "index.db"), NewKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	acct, err := st.Account(context.Background(), "personal")
	if err != nil {
		t.Fatal(err)
	}
	return st, acct
}

func TestOpenMakesAPrivateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(path, NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("index mode %04o, want 0600", mode)
	}
}

func TestOpenChecksTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	key := NewKey()
	st, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	if _, err := Open(path, NewKey()); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("opening with another key: %v, want ErrWrongKey", err)
	}
	st, err = Open(path, key)
	if err != nil {
		t.Fatalf("opening again with the right key: %v", err)
	}
	st.Close()
}

func TestOpenRefusesANewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(path, NewKey())
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(migrations) {
		t.Fatalf("schema version %d, want %d", version, len(migrations))
	}
	if _, err := st.db.Exec("PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Open(path, NewKey()); !errors.Is(err, ErrTooNew) {
		t.Fatalf("got %v, want ErrTooNew", err)
	}
}

// A file at an older version is brought up to date, step by step, and the
// steps are not run again on the next open.
func TestOpenMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	key := NewKey()
	saved := migrations
	t.Cleanup(func() { migrations = saved })

	migrations = saved[:1]
	st, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	migrations = append(append([]string{}, saved[:1]...), "CREATE TABLE later (x INTEGER);")
	for range 2 {
		st, err = Open(path, key)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := st.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version != 2 {
			t.Fatalf("version %d after migrating, want 2", version)
		}
		if _, err := st.db.Exec("INSERT INTO later (x) VALUES (1)"); err != nil {
			t.Fatalf("the new table is missing: %v", err)
		}
		st.Close()
	}
}

func TestAccounts(t *testing.T) {
	st, a := open(t)
	ctx := context.Background()
	again, err := st.Account(ctx, "personal")
	if err != nil {
		t.Fatal(err)
	}
	if again.key != a.key || again.ID() != a.ID() {
		t.Fatal("the same name gave a different account")
	}
	other, err := st.Account(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	if other.key == a.key || other.ID() == a.ID() {
		t.Fatal("two names gave the same account")
	}
	if _, err := st.Account(ctx, ""); err == nil {
		t.Fatal("an account without a name was made")
	}
}

// JMAP ids are 1 to 255 characters from letters, digits, "-" and "_", and
// should not start with a digit or a dash.
var jmapIDRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,254}$`)

func TestIDs(t *testing.T) {
	if got, want := AccountID("personal"), AccountID("personal"); got != want {
		t.Fatal("an account id changed")
	}
	if AccountID("personal") == AccountID("work") {
		t.Fatal("two accounts have the same id")
	}
	seen := make(map[string]bool)
	for _, id := range []string{AccountID("personal"), newID('e'), newID('m'), newID('t')} {
		if !jmapIDRE.MatchString(id) {
			t.Errorf("%q is not a good JMAP id", id)
		}
	}
	for range 1000 {
		id := newID('e')
		if seen[id] {
			t.Fatalf("%s was handed out twice", id)
		}
		seen[id] = true
	}
}

// Nothing sensitive is kept in the clear, in the database or its log.
func TestSealedColumnsAreNotInTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(path, NewKey())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a, err := st.Account(ctx, "personal")
	if err != nil {
		t.Fatal(err)
	}
	e := newEmail(1, "<needle-id@example.org>")
	e.Header = []byte("From: Needle Person <needle@example.org>\r\nSubject: needle in the haystack\r\n")
	e.References = []string{"<needle-parent@example.org>"}
	err = a.Apply(ctx, &Batch{
		Folders: []FolderInfo{{Name: "Needlework", Delimiter: "/", Selectable: true}},
		Syncs:   []FolderSync{{Name: "Needlework", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{e}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := st.db.QueryRow("SELECT id FROM emails").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSummary(ctx, id, []byte(`{"preview":"needle text"}`)); err != nil {
		t.Fatal(err)
	}
	password, err := a.AddDevice(ctx, "phone")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.AddSubscription(ctx, Subscription{
		Device:   "phone",
		ClientID: "needle-client",
		URL:      "https://push.example.org/needle-address",
		Keys:     &PushKeys{P256DH: "BNeedleKey", Auth: "NeedleAuth"},
		Code:     "needle-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddUpload(ctx, "message/rfc822", []byte("Subject: needle upload\r\n\r\nneedle body\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := a.SyncIdentities(ctx, []string{"needle@example.org"}, "Needle Person"); err != nil {
		t.Fatal(err)
	}
	_, err = a.AddSubmission(ctx, Submission{
		Identity: "i1", Email: "e1", Thread: "t1",
		MailFrom: "needle-from@example.org", RcptTo: []string{"needle-to@example.net"},
		Delivery: map[string]Delivery{"needle-to@example.net": {SMTPReply: "250 needle queued", Delivered: "queued", Displayed: "unknown"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	needleName := "Needle Reply"
	_, err = a.AddIdentity(ctx, Identity{
		Name: "Needle Alias", Email: "needle-alias@example.org",
		ReplyTo:       []EmailAddress{{Name: &needleName, Email: "needle-reply@example.org"}},
		Bcc:           []EmailAddress{{Email: "needle-bcc@example.org"}},
		TextSignature: "-- needle", HTMLSignature: "<p>needle</p>",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("PRAGMA wal_checkpoint(FULL)"); err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(data) == 0 {
			continue
		}
		needles := []string{"needle", "Needle", "haystack", password, strings.ReplaceAll(password, "-", "")}
		// Pieces of the password too, two groups at a time: a single group
		// of four letters turns up by chance in a file this size now and
		// then, two together do not.
		groups := strings.Split(password, "-")
		for i := 0; i+1 < len(groups); i++ {
			needles = append(needles, groups[i]+groups[i+1], groups[i]+"-"+groups[i+1])
		}
		for _, needle := range needles {
			if regexp.MustCompile(needle).Match(data) {
				t.Errorf("%s holds %q in the clear", filepath.Base(file), needle)
			}
		}
	}
	st.Close()
}

// The store is used from several goroutines at once: syncs write while
// JMAP requests read.
func TestConcurrentUse(t *testing.T) {
	_, a := open(t)
	ctx := context.Background()
	if err := a.Apply(ctx, &Batch{Folders: []FolderInfo{{Name: "INBOX", Role: "inbox", Selectable: true}}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		var err error
		for uid := uint32(1); uid <= 50 && err == nil; uid++ {
			err = a.Apply(ctx, &Batch{Syncs: []FolderSync{{
				Name: "INBOX", UIDValidity: 1, SyncedUID: uid, Added: []NewEmail{newEmail(uid, "")},
			}}})
		}
		done <- err
	}()
	for range 4 {
		go func() {
			var err error
			for i := 0; i < 50 && err == nil; i++ {
				var ids []string
				if ids, _, err = a.Query(ctx, Query{}); err == nil {
					_, _, err = a.Emails(ctx, ids)
				}
				if err == nil {
					_, _, _, err = a.MailboxCounts(ctx)
				}
			}
			done <- err
		}()
	}
	for range 5 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	ids, _, err := a.Query(ctx, Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 50 {
		t.Fatalf("%d messages, want 50", len(ids))
	}
}

// A failed write leaves nothing behind.
func TestFailedApplyChangesNothing(t *testing.T) {
	st, a := open(t)
	ctx := context.Background()
	before, err := a.State(ctx, TypeMailbox)
	if err != nil {
		t.Fatal(err)
	}
	err = a.Apply(ctx, &Batch{
		Folders: []FolderInfo{{Name: "INBOX", Selectable: true}},
		Syncs:   []FolderSync{{Name: "Elsewhere", UIDValidity: 1}},
	})
	if err == nil {
		t.Fatal("a sync of an unknown folder was accepted")
	}
	after, err := a.State(ctx, TypeMailbox)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("the state moved after a failed write")
	}
	var n int
	if err := st.db.QueryRowContext(ctx, "SELECT count(*) FROM mailboxes").Scan(&n); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d mailboxes after a failed write", n)
	}
}

// An index made by an older Kittiwake and opened with the wrong key is
// refused before it is brought up to date, and left as it was.
func TestOpenWithTheWrongKeyChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	key := NewKey()
	saved := migrations
	t.Cleanup(func() { migrations = saved })

	migrations = saved[:1]
	st, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	migrations = append(append([]string{}, saved[:1]...), "CREATE TABLE later (x INTEGER);")
	if _, err := Open(path, NewKey()); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("opening with another key: %v, want ErrWrongKey", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the index changed")
	}

	// With the right key it is brought up to date as usual.
	st, err = Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.db.Exec("INSERT INTO later (x) VALUES (1)"); err != nil {
		t.Fatalf("the new table is missing: %v", err)
	}
}
