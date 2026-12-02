package imapread

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// writeCommands are the commands the writer may send besides the reader's.
var writeCommands = []string{"NOOP", "SELECT", "UID STORE", "UID MOVE", "UID COPY", "UID EXPUNGE", "APPEND", "CREATE", "RENAME", "DELETE", "SUBSCRIBE", "UNSUBSCRIBE"}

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
	got, err := w.Append(ctx, "Drafts", []string{`\Draft`, `\Seen`}, date, []byte(multipart))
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
	if _, err := w.Append(ctx, "Nowhere", nil, time.Time{}, []byte("x\r\n")); !errors.Is(err, ErrNoFolder) {
		t.Errorf("to a missing folder: %v", err)
	}
	checkCommands(t, srv)
}

// A NO from the server is a refusal of the change, with the server's code
// and its words kept apart from the error's own text. A server that is
// unavailable for now has not refused, and neither has one whose folder is
// missing, which has an error of its own.
func TestRefusal(t *testing.T) {
	srv := imaptest.NewServer(t, imaptest.WithCaps(imap.CapUIDPlus))
	uid := srv.Deliver("INBOX")
	r, _ := newReader(t, srv, imaptest.Password)
	w := NewWriter(r)
	ctx := context.Background()
	v := validity(t, r, "INBOX")
	seen := func(folder string) error {
		return w.SetFlags(ctx, folder, v, []uint32{uid}, []string{`\Seen`}, nil)
	}

	srv.Refuse("STORE", imap.ResponseCodeNoPerm)
	err := seen("INBOX")
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Code != imap.ResponseCodeNoPerm || !strings.Contains(refusal.Text, imaptest.RefusalText()) {
		t.Fatalf("a refused change: %v (%+v)", err, refusal)
	}
	if strings.Contains(err.Error(), imaptest.RefusalText()) {
		t.Errorf("the server's own words are in the error: %v", err)
	}

	srv.Refuse("STORE", imap.ResponseCodeUnavailable)
	if err := seen("INBOX"); err == nil || errors.As(err, new(*Refusal)) {
		t.Errorf("a server that is unavailable for now: %v, want an error that is not a refusal", err)
	}
	srv.Refuse("STORE", "")
	if err := seen("Nowhere"); !errors.Is(err, ErrNoFolder) || errors.As(err, new(*Refusal)) {
		t.Errorf("a missing folder: %v, want ErrNoFolder and no refusal", err)
	}
	if _, err := w.Append(ctx, "Nowhere", nil, time.Time{}, []byte(multipart)); !errors.Is(err, ErrNoFolder) || errors.As(err, new(*Refusal)) {
		t.Errorf("a message for a missing folder: %v, want ErrNoFolder and no refusal", err)
	}
	if err := seen("INBOX"); err != nil {
		t.Fatalf("once the server takes changes again: %v", err)
	}
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections: a refusal is no reason to give one up", n)
	}
}

// scriptedLogin answers what a client sends before it gets to work.
func scriptedLogin(name string) []string {
	if name == "AUTHENTICATE" {
		return []string{"{tag} OK [CAPABILITY IMAP4rev1 UIDPLUS] logged in"}
	}
	return nil
}

const scriptedGreeting = "* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready"

// takeAppend reads the message of an APPEND command and its closing line
// break, and reports whether all of it arrived.
func takeAppend(c *imaptest.Conn, args string) bool {
	size, ok := imaptest.LiteralSize(args)
	if !ok {
		return false
	}
	c.Continue()
	return c.Discard(size+2) == size+2
}

// A connection kept from earlier work may be dead without the client
// knowing. A change is not risked on it: the connection is checked first,
// and the message is added once, on a new one.
func TestAppendChecksAKeptConnection(t *testing.T) {
	var appended atomic.Int64
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(scriptedGreeting)
		c.Serve(func(name, args string) []string {
			switch name {
			case "NOOP":
				// The first connection has died quietly.
				c.Close()
				return []string{}
			case "APPEND":
				if takeAppend(c, args) {
					appended.Add(1)
				}
				return []string{"{tag} OK [APPENDUID 7 1] done"}
			}
			return scriptedLogin(name)
		})
	})
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	if _, err := r.Folders(ctx); err != nil { // leaves a connection to be kept
		t.Fatal(err)
	}
	got, err := NewWriter(r).Append(ctx, "INBOX", nil, time.Time{}, []byte(multipart))
	if err != nil {
		t.Fatalf("adding a message after the kept connection died: %v", err)
	}
	if got.UID != 1 || got.UIDValidity != 7 {
		t.Errorf("added as %+v", got)
	}
	if n := appended.Load(); n != 1 {
		t.Errorf("the message was added %d times, want once", n)
	}
	if srv.Count("APPEND") != 1 || srv.Connections() != 2 {
		t.Errorf("%d APPEND commands on %d connections, want 1 on the second of 2", srv.Count("APPEND"), srv.Connections())
	}
}

// A message that is lost part-way is reported and not sent again: the
// server may have filed it. The connection it was on is not used again,
// since the server would take the next command for the rest of the message.
func TestAppendIsNotRepeated(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(scriptedGreeting)
		c.Serve(func(name, args string) []string {
			if name == "APPEND" {
				size, _ := imaptest.LiteralSize(args)
				c.Continue()
				c.Discard(size / 2)
				c.Close()
				return []string{}
			}
			return scriptedLogin(name)
		})
	})
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	if _, err := r.Folders(ctx); err != nil { // so that the message goes over a kept connection
		t.Fatal(err)
	}
	if _, err := NewWriter(r).Append(ctx, "INBOX", nil, time.Time{}, []byte(multipart)); err == nil {
		t.Fatal("a message that was cut off part-way was reported as added")
	}
	if n := srv.Count("APPEND"); n != 1 {
		t.Fatalf("APPEND was sent %d times, want once", n)
	}
	started := time.Now()
	if _, err := r.Folders(ctx); err != nil {
		t.Fatalf("the next piece of work: %v", err)
	}
	if took := time.Since(started); took > patience/2 {
		t.Errorf("the next piece of work took %s: it went over the connection the message was lost on", took)
	}
	if n := srv.Connections(); n != 2 {
		t.Errorf("%d connections, want 2: the one the message was lost on, and a new one", n)
	}
}

// A change other than adding a message is not repeated either. On a server
// without MOVE a message is copied and the original deleted; copying it
// twice would leave two.
func TestMoveIsNotRepeated(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(scriptedGreeting)
		c.Serve(func(name, args string) []string {
			switch name {
			case "SELECT":
				return []string{"* 1 EXISTS", "* OK [UIDVALIDITY 7] ok", "* OK [UIDNEXT 2] ok", "{tag} OK [READ-WRITE] done"}
			case "UID COPY":
				// Copied, but the answer never reaches the client.
				c.Close()
				return []string{}
			}
			return scriptedLogin(name)
		})
	})
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	if _, err := r.Folders(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWriter(r).Move(ctx, "INBOX", 7, []uint32{1}, "Archive"); err == nil {
		t.Fatal("a move whose answer was lost was reported as done")
	}
	if n := srv.Count("UID COPY"); n != 1 {
		t.Fatalf("UID COPY was sent %d times, want once", n)
	}
}

// A server's counts are not taken as the measure of what to make room
// for: a folder said to hold four thousand million messages, or a COPYUID
// that names millions of UIDs for one message moved, costs no more than
// what the server actually sends.
func TestNumbersFromTheServerAreNotTrustedWithMemory(t *testing.T) {
	var copies atomic.Int64
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(scriptedGreeting)
		c.Serve(func(name, args string) []string {
			switch name {
			case "EXAMINE", "SELECT":
				return []string{"* 4294967295 EXISTS", "* OK [UIDVALIDITY 7] ok", "* OK [UIDNEXT 3] ok", "{tag} OK done"}
			case "UID FETCH":
				return []string{`* 1 FETCH (UID 1 FLAGS (\Seen))`, "* 2 FETCH (UID 2 FLAGS ())", "{tag} OK done"}
			case "UID COPY":
				if copies.Add(1) == 1 {
					return []string{"{tag} OK [COPYUID 9 1:4000000 1] done"}
				}
				return []string{"{tag} OK [COPYUID 9 1 5,1:4000000] done"}
			}
			return scriptedLogin(name)
		})
	})
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	allocated := func(do func()) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		do()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	const most = 32 << 20

	var contents *Contents
	var err error
	if n := allocated(func() { contents, err = r.Contents(ctx, "INBOX") }); n > most {
		t.Errorf("listing a folder of two messages took %d MB", n>>20)
	}
	if err != nil || len(contents.Flags) != 2 {
		t.Errorf("listed %v, %v", contents, err)
	}

	// The UIDs the message left and reached, in turn.
	for range 2 {
		var moved Moved
		if n := allocated(func() { moved, err = NewWriter(r).Move(ctx, "INBOX", 7, []uint32{1}, "Archive") }); n > most {
			t.Errorf("moving one message took %d MB", n>>20)
		}
		if err != nil || moved.UIDValidity != 9 || moved.UIDs != nil {
			t.Errorf("moved %+v, %v", moved, err)
		}
	}
}

// A large message on a slow line takes longer than one command may, and
// so may the server to file it. Neither is cut off while it is moving.
func TestAppendOnASlowLine(t *testing.T) {
	const limit = time.Second
	message := []byte("Subject: large\r\n\r\n" + strings.Repeat(strings.Repeat("x", 76)+"\r\n", 32<<20/78))
	for _, test := range []struct {
		name string
		take func(c *imaptest.Conn, size int)
	}{
		{"slow to arrive", func(c *imaptest.Conn, size int) {
			// Longer than the limit in all, with no pause near it.
			for left := size + 2; left > 0; left -= 4 << 20 {
				c.Discard(min(left, 4<<20))
				time.Sleep(limit * 3 / 10)
			}
		}},
		{"slow to file", func(c *imaptest.Conn, size int) {
			c.Discard(size + 2)
			time.Sleep(2 * limit)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
				c.Send(scriptedGreeting)
				c.Serve(func(name, args string) []string {
					if name == "APPEND" {
						size, _ := imaptest.LiteralSize(args)
						c.Continue()
						test.take(c, size)
						return []string{"{tag} OK [APPENDUID 7 1] done"}
					}
					return scriptedLogin(name)
				})
			})
			r, _ := newReader(t, srv, "pw")
			r.commandTimeout = limit
			started := time.Now()
			if _, err := NewWriter(r).Append(context.Background(), "INBOX", nil, time.Time{}, message); err != nil {
				t.Fatalf("after %s: %v", time.Since(started).Round(time.Millisecond), err)
			}
			if took := time.Since(started); took < limit {
				t.Fatalf("the message took %s, so the limit of %s was not tested", took, limit)
			}
		})
	}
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
