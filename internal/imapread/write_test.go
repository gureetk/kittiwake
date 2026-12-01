package imapread

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// writeCommands are the commands the writer may send besides the reader's.
var writeCommands = []string{"SELECT", "UID STORE", "UID MOVE", "UID COPY", "UID EXPUNGE", "APPEND", "CREATE", "RENAME", "DELETE", "SUBSCRIBE", "UNSUBSCRIBE"}

// checkCommands fails the test for any command outside the reader's and
// the writer's lists. A bare EXPUNGE above all: it would remove every
// message marked \Deleted in the folder, other clients' too.
func checkCommands(t *testing.T, srv *imaptest.Server) {
	t.Helper()
	for _, cmd := range srv.Commands() {
		if !slices.Contains(readOnly, cmd) && !slices.Contains(writeCommands, cmd) {
			t.Errorf("the writer sent %s", cmd)
		}
	}
}

func flagsOf(t *testing.T, r *Reader, folder string) map[uint32][]string {
	t.Helper()
	c, err := r.Contents(context.Background(), folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range c.Flags {
		slices.Sort(f)
	}
	return c.Flags
}

func validity(t *testing.T, r *Reader, folder string) uint32 {
	t.Helper()
	c, err := r.Contents(context.Background(), folder)
	if err != nil {
		t.Fatal(err)
	}
	return c.UIDValidity
}

func TestSetFlags(t *testing.T) {
	srv := imaptest.NewServer(t)
	uid := srv.Deliver("INBOX")
	other := srv.Deliver("INBOX")
	r, _ := newReader(t, srv, imaptest.Password)
	w := NewWriter(r)
	ctx := context.Background()
	v := validity(t, r, "INBOX")

	if err := w.SetFlags(ctx, "INBOX", v, []uint32{uid}, []string{`\Seen`, "$label1"}, nil); err != nil {
		t.Fatal(err)
	}
	got := flagsOf(t, r, "INBOX")
	if !slices.Equal(got[uid], []string{"$label1", `\Seen`}) || len(got[other]) != 0 {
		t.Fatalf("flags after adding: %v", got)
	}

	// A flag another client set meanwhile stays.
	srv.SetFlags("INBOX", uid, imap.FlagSeen, "$label1", imap.FlagFlagged)
	if err := w.SetFlags(ctx, "INBOX", v, []uint32{uid}, nil, []string{`\Seen`}); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, r, "INBOX"); !slices.Equal(got[uid], []string{"$label1", `\Flagged`}) {
		t.Fatalf("flags after removing: %v", got[uid])
	}
	if err := w.SetFlags(ctx, "INBOX", v, []uint32{uid}, []string{"$label2"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, r, "INBOX"); !slices.Equal(got[uid], []string{"$label1", "$label2", `\Flagged`}) {
		t.Fatalf("flags after adding one more: %v", got[uid])
	}

	if err := w.SetFlags(ctx, "INBOX", v+1, []uint32{uid}, []string{`\Answered`}, nil); !errors.Is(err, ErrRenumbered) {
		t.Errorf("with another UIDVALIDITY: %v", err)
	}
	if got := flagsOf(t, r, "INBOX"); slices.Contains(got[uid], `\Answered`) {
		t.Error("changed a renumbered folder")
	}
	if err := w.SetFlags(ctx, "Nowhere", 0, []uint32{uid}, []string{`\Seen`}, nil); !errors.Is(err, ErrNoFolder) {
		t.Errorf("in a missing folder: %v", err)
	}
	checkCommands(t, srv)
}

func TestMove(t *testing.T) {
	for _, tc := range []struct {
		name     string
		caps     []imap.Cap
		expunged bool // whether the originals go, or stay marked \Deleted
	}{
		{"with MOVE", []imap.Cap{imap.CapMove, imap.CapUIDPlus}, true},
		{"with UIDPLUS only", []imap.Cap{imap.CapUIDPlus}, true},
		{"with neither", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := imaptest.NewServer(t, imaptest.WithCaps(tc.caps...))
			srv.CreateFolder("Archive")
			a := srv.Deliver("INBOX")
			b := srv.Deliver("INBOX")
			kept := srv.Deliver("INBOX")
			// Another client's message marked for deletion must survive.
			theirs := srv.Deliver("INBOX")
			srv.SetFlags("INBOX", theirs, imap.FlagDeleted)
			r, _ := newReader(t, srv, imaptest.Password)
			w := NewWriter(r)
			ctx := context.Background()

			moved, err := w.Move(ctx, "INBOX", validity(t, r, "INBOX"), []uint32{a, b}, "Archive")
			if err != nil {
				t.Fatal(err)
			}
			archive := flagsOf(t, r, "Archive")
			if len(archive) != 2 {
				t.Fatalf("Archive holds %v", archive)
			}
			if moved.UIDs != nil {
				if len(moved.UIDs) != 2 || archive[moved.UIDs[a]] == nil || archive[moved.UIDs[b]] == nil || moved.UIDs[a] == moved.UIDs[b] ||
					moved.UIDValidity != validity(t, r, "Archive") {
					t.Errorf("moved %v, Archive %v", moved, archive)
				}
			}
			inbox := flagsOf(t, r, "INBOX")
			if inbox[kept] == nil || inbox[theirs] == nil {
				t.Errorf("a message that was not moved is gone: %v", inbox)
			}
			for _, uid := range []uint32{a, b} {
				f, there := inbox[uid]
				switch {
				case tc.expunged && there:
					t.Errorf("%d is still in the inbox", uid)
				case !tc.expunged && (!there || !slices.Contains(f, `\Deleted`)):
					t.Errorf("%d: %v; without UIDPLUS it stays, marked deleted", uid, f)
				}
			}
			if slices.Contains(srv.Commands(), "EXPUNGE") {
				t.Error("a bare EXPUNGE was sent")
			}
			checkCommands(t, srv)

			if _, err := w.Move(ctx, "INBOX", 0, []uint32{kept}, "Nowhere"); !errors.Is(err, ErrNoFolder) {
				t.Errorf("to a missing folder: %v", err)
			}
		})
	}
}

func TestDelete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		caps     []imap.Cap
		expunged bool
	}{
		{"with UIDPLUS", []imap.Cap{imap.CapUIDPlus}, true},
		{"without", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := imaptest.NewServer(t, imaptest.WithCaps(tc.caps...))
			gone := srv.Deliver("INBOX")
			kept := srv.Deliver("INBOX")
			theirs := srv.Deliver("INBOX")
			srv.SetFlags("INBOX", theirs, imap.FlagDeleted)
			r, _ := newReader(t, srv, imaptest.Password)
			w := NewWriter(r)
			if err := w.Delete(context.Background(), "INBOX", validity(t, r, "INBOX"), []uint32{gone}); err != nil {
				t.Fatal(err)
			}
			inbox := flagsOf(t, r, "INBOX")
			if inbox[kept] == nil || inbox[theirs] == nil {
				t.Errorf("deleted too much: %v", inbox)
			}
			if f, there := inbox[gone]; tc.expunged == there || !tc.expunged && !slices.Contains(f, `\Deleted`) {
				t.Errorf("the deleted message: %v, %v", f, there)
			}
			if slices.Contains(srv.Commands(), "EXPUNGE") {
				t.Error("a bare EXPUNGE was sent")
			}
			checkCommands(t, srv)
		})
	}
}

func TestAppend(t *testing.T) {
	srv := imaptest.NewServer(t, imaptest.WithCaps(imap.CapUIDPlus))
	srv.CreateFolder("Drafts")
	r, _ := newReader(t, srv, imaptest.Password)
	w := NewWriter(r)
	ctx := context.Background()
	date := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	got, err := w.Append(ctx, "Drafts", []string{`\Draft`, `\Seen`}, date, int64(len(multipart)), strings.NewReader(multipart))
	if err != nil {
		t.Fatal(err)
	}
	if got.UID == 0 || got.UIDValidity != validity(t, r, "Drafts") {
		t.Fatalf("appended as %+v", got)
	}
	if f := flagsOf(t, r, "Drafts")[got.UID]; !slices.Equal(f, []string{`\Draft`, `\Seen`}) {
		t.Errorf("flags %v", f)
	}
	h, err := r.Headers(ctx, "Drafts", got.UIDValidity, []uint32{got.UID}, []string{"Subject"})
	if err != nil || len(h) != 1 || !h[0].Received.Equal(date) || h[0].Size != int64(len(multipart)) {
		t.Errorf("headers %+v, %v", h, err)
	}
	if _, err := w.Append(ctx, "Nowhere", nil, time.Time{}, 3, strings.NewReader("x\r\n")); !errors.Is(err, ErrNoFolder) {
		t.Errorf("to a missing folder: %v", err)
	}
	checkCommands(t, srv)
}

func TestFolderChanges(t *testing.T) {
	srv := imaptest.NewServer(t, imaptest.WithCaps(imap.CapListExtended))
	r, _ := newReader(t, srv, imaptest.Password)
	w := NewWriter(r)
	ctx := context.Background()
	names := func() map[string]bool {
		t.Helper()
		folders, err := r.Folders(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, f := range folders {
			out[f.Name] = f.Subscribed
		}
		return out
	}

	if err := w.CreateFolder(ctx, "Projects"); err != nil {
		t.Fatal(err)
	}
	if err := w.Subscribe(ctx, "Projects", true); err != nil {
		t.Fatal(err)
	}
	if got := names(); !got["Projects"] {
		t.Fatalf("after making and subscribing: %v", got)
	}
	if err := w.Subscribe(ctx, "Projects", false); err != nil {
		t.Fatal(err)
	}
	if got, ok := names()["Projects"]; !ok || got {
		t.Fatalf("after unsubscribing: %v", names())
	}
	if err := w.RenameFolder(ctx, "Projects", "Work"); err != nil {
		t.Fatal(err)
	}
	if got := names(); got["Projects"] || !hasKey(got, "Work") {
		t.Fatalf("after renaming: %v", got)
	}
	if err := w.DeleteFolder(ctx, "Work"); err != nil {
		t.Fatal(err)
	}
	if got := names(); hasKey(got, "Work") {
		t.Fatalf("after deleting: %v", got)
	}
	if err := w.DeleteFolder(ctx, "Work"); !errors.Is(err, ErrNoFolder) {
		t.Errorf("deleting it again: %v", err)
	}
	if err := w.CreateFolder(ctx, "INBOX"); err == nil {
		t.Error("made a folder that exists")
	}
	checkCommands(t, srv)
}

func hasKey(m map[string]bool, k string) bool {
	_, ok := m[k]
	return ok
}
