package imapread

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// lazyServer is a mail server that brings a session up to date only when
// a folder is opened. A message delivered since then is not in the
// session's view, and a fetch of it finds nothing, as on some real
// servers. Each message's structure and content name its folder and UID.
type lazyServer struct {
	*imaptest.Scripted

	mu      sync.Mutex
	folders map[string]*lazyFolder
	refuse  int        // how many fetches to answer NO
	hangUp  bool       // cut the connection after a fetch that finds nothing
	conns   [][]string // the commands each connection sent, in order
	open    []*imaptest.Conn

	// goneAs, when set, is how a fetch of the content of a message that is
	// gone, though still in the session's view, ends: after an empty
	// section, with "OK" or "NO" (RFC 2180, 4.1).
	goneAs string
	blank  map[uint32]bool // messages whose content is empty
}

type lazyFolder struct {
	validity uint32
	next     uint32 // UIDNEXT, or zero to leave it out
	uids     []uint32
}

func newLazyServer(t *testing.T) *lazyServer {
	s := &lazyServer{folders: map[string]*lazyFolder{
		"INBOX":   {validity: 7, next: 3, uids: []uint32{1, 2}},
		"Archive": {validity: 9, next: 3, uids: []uint32{1, 2}},
	}}
	s.Scripted = imaptest.NewScripted(t, s.serve)
	return s
}

// deliver adds a message to a folder and returns its UID.
func (s *lazyServer) deliver(folder string) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[folder]
	uid := max(f.next, 1)
	f.uids = append(f.uids, uid)
	f.next = uid + 1
	return uid
}

// renumber gives a folder a new UIDVALIDITY.
func (s *lazyServer) renumber(folder string) {
	s.mu.Lock()
	s.folders[folder].validity++
	s.mu.Unlock()
}

// drop cuts every connection without a goodbye.
func (s *lazyServer) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.open {
		c.Close()
	}
	s.open = nil
}

func (s *lazyServer) setRefuse(n int) {
	s.mu.Lock()
	s.refuse = n
	s.mu.Unlock()
}

// commands returns the commands sent so far by the connections together,
// leaving out logging in.
func (s *lazyServer) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.conns {
		out = append(out, c...)
	}
	return out
}

// commandsOn returns the commands the nth connection sent, from 0.
func (s *lazyServer) commandsOn(n int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n >= len(s.conns) {
		return nil
	}
	return slices.Clone(s.conns[n])
}

func (s *lazyServer) serve(c *imaptest.Conn) {
	s.mu.Lock()
	n := len(s.conns)
	s.conns = append(s.conns, nil)
	s.open = append(s.open, c)
	s.mu.Unlock()

	var open string
	var view []uint32
	c.Send(scriptedGreeting)
	for {
		tag, name, args, ok := c.Command()
		if !ok {
			return
		}
		s.mu.Lock()
		if name != "AUTHENTICATE" && name != "CAPABILITY" && name != "LOGOUT" {
			s.conns[n] = append(s.conns[n], name)
		}
		lines, hangUp := s.answer(name, args, &open, &view)
		s.mu.Unlock()
		for _, line := range lines {
			c.Send(strings.ReplaceAll(line, "{tag}", tag))
		}
		if hangUp || name == "LOGOUT" {
			return
		}
	}
}

// answer works out the reply to a command, given the folder the session
// has open and the messages in its view. hangUp asks for the connection to
// be cut after the reply.
func (s *lazyServer) answer(name, args string, open *string, view *[]uint32) (lines []string, hangUp bool) {
	switch name {
	case "AUTHENTICATE":
		return []string{"{tag} OK [CAPABILITY IMAP4rev1] logged in"}, false
	case "LOGOUT":
		return []string{"* BYE logging out", "{tag} OK done"}, false
	case "EXAMINE", "SELECT":
		*open, *view = "", nil
		f, ok := s.folders[strings.Trim(args, `"`)]
		if !ok {
			return []string{"{tag} NO [NONEXISTENT] no such folder"}, false
		}
		*open, *view = strings.Trim(args, `"`), slices.Clone(f.uids)
		lines := []string{fmt.Sprintf("* %d EXISTS", len(f.uids)), fmt.Sprintf("* OK [UIDVALIDITY %d] ok", f.validity)}
		if f.next != 0 {
			lines = append(lines, fmt.Sprintf("* OK [UIDNEXT %d] ok", f.next))
		}
		return append(lines, "{tag} OK done"), false
	case "UID FETCH":
		if s.refuse > 0 {
			s.refuse--
			return []string{"{tag} NO not now"}, false
		}
		set, items, _ := strings.Cut(args, " ")
		uid, err := strconv.ParseUint(set, 10, 32)
		if err != nil || !slices.Contains(*view, uint32(uid)) {
			hangUp, s.hangUp = s.hangUp, false
			return []string{"{tag} OK done"}, hangUp
		}
		text := fmt.Sprintf("%s %d", *open, uid)
		seq := slices.Index(*view, uint32(uid)) + 1
		if strings.Contains(items, "BODYSTRUCTURE") {
			return []string{fmt.Sprintf(`* %d FETCH (UID %d BODYSTRUCTURE ("TEXT" "PLAIN" NIL NIL %q "7BIT" %d 1))`, seq, uid, text, len(text)), "{tag} OK done"}, false
		}
		if s.goneAs != "" && !slices.Contains(s.folders[*open].uids, uint32(uid)) {
			return []string{fmt.Sprintf("* %d FETCH (UID %d BODY[] {0}", seq, uid), ")", "{tag} " + s.goneAs + " gone"}, false
		}
		if s.blank[uint32(uid)] {
			text = ""
		}
		return []string{fmt.Sprintf("* %d FETCH (UID %d BODY[] {%d}", seq, uid, len(text)), text + ")", "{tag} OK done"}, false
	}
	return []string{"{tag} OK done"}, false
}

// whose returns the text a structure from the lazy server carries: the
// folder and UID it came from.
func whose(bs imap.BodyStructure) string {
	if part, ok := bs.(*imap.BodyStructureSinglePart); ok {
		return part.Description
	}
	return fmt.Sprintf("%#v", bs)
}

func structureOf(t *testing.T, r *Reader, folder string, validity, uid uint32) string {
	t.Helper()
	bs, err := r.Structure(context.Background(), folder, validity, uid)
	if err != nil {
		t.Fatalf("structure of %s %d: %v", folder, uid, err)
	}
	if bs == nil {
		return "nothing"
	}
	return whose(bs)
}

func sectionOf(t *testing.T, r *Reader, folder string, validity, uid uint32) string {
	t.Helper()
	rc, err := r.Open(context.Background(), folder, validity, uid, Section{})
	if errors.Is(err, ErrNoMessage) {
		return "nothing"
	}
	if err != nil {
		t.Fatalf("section of %s %d: %v", folder, uid, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// since returns the commands sent after the first n.
func since(all []string, n int) []string { return all[n:] }

// Reading the structure and content of several messages of one folder,
// one after another, opens the folder once.
func TestReadsOfOneFolderOpenItOnce(t *testing.T) {
	srv := imaptest.NewServer(t)
	var uids []uint32
	for range 3 {
		uids = append(uids, srv.DeliverMessage("INBOX", multipart))
	}
	r, _ := newReader(t, srv, imaptest.Password)
	ctx := context.Background()
	st, err := r.Statuses(ctx, []string{"INBOX"})
	if err != nil {
		t.Fatal(err)
	}
	v := st["INBOX"].UIDValidity
	before := len(srv.Commands())
	for _, uid := range uids {
		bs, err := r.Structure(ctx, "INBOX", v, uid)
		if mp, ok := bs.(*imap.BodyStructureMultiPart); err != nil || !ok || len(mp.Children) != 2 {
			t.Fatalf("structure of %d: %#v, %v", uid, bs, err)
		}
		rc, err := r.Open(ctx, "INBOX", v, uid, Section{Part: []int{1}})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "Here they are." {
			t.Errorf("first part of %d: %q", uid, data)
		}
	}
	want := []string{"EXAMINE", "UID FETCH", "UID FETCH", "UID FETCH", "UID FETCH", "UID FETCH", "UID FETCH"}
	if got := since(srv.Commands(), before); !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}

	// Listing the folder opens it afresh, as do headers and searches, and
	// leaves it open for the reads that follow.
	for _, read := range []func() error{
		func() error { _, err := r.Contents(ctx, "INBOX"); return err },
		func() error { _, err := r.Headers(ctx, "INBOX", v, uids, []string{"Subject"}); return err },
		func() error { _, err := r.Search(ctx, "INBOX", v, &imap.SearchCriteria{}); return err },
	} {
		before = len(srv.Commands())
		if err := read(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Structure(ctx, "INBOX", v, uids[0]); err != nil {
			t.Fatal(err)
		}
		if got := since(srv.Commands(), before); len(got) != 3 || got[0] != "EXAMINE" || got[2] != "UID FETCH" {
			t.Errorf("sent %v", got)
		}
	}
}

// A message delivered after the folder was opened may not be in the
// session's view. Its UID is at or above the UIDNEXT the server gave then,
// so the folder is opened again before it is read.
func TestAMessageDeliveredSinceIsFound(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	if got := structureOf(t, r, "INBOX", 7, 1); got != "INBOX 1" {
		t.Fatalf("structure %q", got)
	}
	uid := srv.deliver("INBOX")
	n := len(srv.commands())
	if got := structureOf(t, r, "INBOX", 7, uid); got != fmt.Sprintf("INBOX %d", uid) {
		t.Errorf("structure of the new message: %q", got)
	}
	uid = srv.deliver("INBOX")
	if got := sectionOf(t, r, "INBOX", 7, uid); got != fmt.Sprintf("INBOX %d", uid) {
		t.Errorf("content of the new message: %q", got)
	}
	// Both are now below the UIDNEXT last given.
	if got := structureOf(t, r, "INBOX", 7, uid-1); got != fmt.Sprintf("INBOX %d", uid-1) {
		t.Errorf("structure %q", got)
	}
	want := []string{"EXAMINE", "UID FETCH", "EXAMINE", "UID FETCH", "UID FETCH"}
	if got := since(srv.commands(), n); !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// What one folder holds is not read from another: a folder opened in
// between, by a read or by a failed attempt, is noticed.
func TestAnotherFolderInBetween(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	structureOf(t, r, "INBOX", 7, 1)
	if got := structureOf(t, r, "Archive", 9, 1); got != "Archive 1" {
		t.Errorf("structure %q", got)
	}
	if got := sectionOf(t, r, "INBOX", 7, 2); got != "INBOX 2" {
		t.Errorf("content %q", got)
	}
	// Archive is opened, but under another UIDVALIDITY than expected.
	if _, err := r.Structure(ctx, "Archive", 8, 1); !errors.Is(err, ErrRenumbered) {
		t.Errorf("a renumbered folder: %v", err)
	}
	if got := structureOf(t, r, "INBOX", 7, 1); got != "INBOX 1" {
		t.Errorf("after a renumbered folder was opened: %q", got)
	}
	// A folder that is not there; the server has then nothing open.
	if _, err := r.Structure(ctx, "Missing", 7, 1); !errors.Is(err, ErrNoFolder) {
		t.Errorf("a missing folder: %v", err)
	}
	if got := sectionOf(t, r, "INBOX", 7, 1); got != "INBOX 1" {
		t.Errorf("after a missing folder: %q", got)
	}
	if got, want := slices.DeleteFunc(srv.commands(), func(c string) bool { return c != "EXAMINE" }), 7; len(got) != want {
		t.Errorf("%d EXAMINE, want %d: %v", len(got), want, srv.commands())
	}
}

// A caller that expects another UIDVALIDITY than the one the folder was
// opened under gets the folder opened again, and ErrRenumbered as before.
// So does a caller that does not know the UIDVALIDITY, which always gets
// the folder opened.
func TestAnotherUIDValidity(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	structureOf(t, r, "INBOX", 7, 1)
	if _, err := r.Structure(ctx, "INBOX", 6, 1); !errors.Is(err, ErrRenumbered) {
		t.Errorf("structure under another UIDVALIDITY: %v", err)
	}
	if _, err := r.Open(ctx, "INBOX", 6, 1, Section{}); !errors.Is(err, ErrRenumbered) {
		t.Errorf("content under another UIDVALIDITY: %v", err)
	}
	structureOf(t, r, "INBOX", 0, 1)
	sectionOf(t, r, "INBOX", 0, 1)

	// The server renumbers the folder. A message at or above the UIDNEXT
	// given when it was opened has it opened again, which shows the change.
	srv.renumber("INBOX")
	if _, err := r.Structure(ctx, "INBOX", 7, 3); !errors.Is(err, ErrRenumbered) {
		t.Errorf("structure after the folder was renumbered: %v", err)
	}
	want := []string{"EXAMINE", "UID FETCH", "EXAMINE", "EXAMINE", "EXAMINE", "UID FETCH", "EXAMINE", "UID FETCH", "EXAMINE"}
	if got := srv.commands(); !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// A server that leaves UIDNEXT out, or UIDVALIDITY, gives nothing to tell
// a message delivered since by, and the folder is opened for every read.
func TestNoUIDNextNoReuse(t *testing.T) {
	for _, leaveOut := range []string{"UIDNEXT", "UIDVALIDITY"} {
		t.Run(leaveOut, func(t *testing.T) {
			srv := newLazyServer(t)
			srv.mu.Lock()
			if leaveOut == "UIDNEXT" {
				srv.folders["INBOX"].next = 0
			} else {
				srv.folders["INBOX"].validity = 0
			}
			srv.mu.Unlock()
			r, _ := newReader(t, srv, "pw")
			v := uint32(7)
			if leaveOut == "UIDVALIDITY" {
				v = 0
			}
			for range 2 {
				if got := structureOf(t, r, "INBOX", v, 1); got != "INBOX 1" {
					t.Errorf("structure %q", got)
				}
				if got := sectionOf(t, r, "INBOX", v, 2); got != "INBOX 2" {
					t.Errorf("content %q", got)
				}
			}
			if n := srv.Count("EXAMINE"); n != 4 {
				t.Errorf("%d EXAMINE for 4 reads, want 4: %v", n, srv.commands())
			}
		})
	}
}

// A change through the writer may close or alter the folder that is open,
// so the next read opens it again.
func TestAChangeForgetsTheOpenFolder(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	w := NewWriter(r)
	structureOf(t, r, "INBOX", 7, 1)
	if err := w.CreateFolder(ctx, "Projects"); err != nil {
		t.Fatal(err)
	}
	structureOf(t, r, "INBOX", 7, 1)
	if err := w.SetFlags(ctx, "INBOX", 7, []uint32{1}, []string{`\Flagged`}, nil); err != nil {
		t.Fatal(err)
	}
	sectionOf(t, r, "INBOX", 7, 1)
	want := []string{"EXAMINE", "UID FETCH", "NOOP", "CREATE", "EXAMINE", "UID FETCH", "NOOP", "SELECT", "UID STORE", "EXAMINE", "UID FETCH"}
	if got := srv.commands(); !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

// A folder opened read-write for a change is never taken for one opened
// read-only.
func TestASelectedFolderIsNotRemembered(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	err := r.with(context.Background(), func(c *conn) error {
		if _, err := c.examine("INBOX", 7); err != nil {
			return err
		}
		if !c.holds("INBOX", 7, 1) {
			t.Error("a folder just opened read-only is not held")
		}
		if _, err := c.selectFolder("INBOX", 7); err != nil {
			return err
		}
		if c.holds("INBOX", 7, 1) {
			t.Error("a folder opened read-write is taken for one opened read-only")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A refusal on a folder that was not opened afresh is not believed: the
// folder is opened again and the read asked once more. A refusal on a
// folder opened afresh stands, and leaves nothing remembered.
func TestARefusedReadIsAskedAgain(t *testing.T) {
	for _, read := range []string{"structure", "content"} {
		t.Run(read, func(t *testing.T) {
			srv := newLazyServer(t)
			r, _ := newReader(t, srv, "pw")
			ctx := context.Background()
			get := func(uid uint32) (string, error) {
				if read == "structure" {
					bs, err := r.Structure(ctx, "INBOX", 7, uid)
					if err != nil || bs == nil {
						return "", err
					}
					return whose(bs), nil
				}
				rc, err := r.Open(ctx, "INBOX", 7, uid, Section{})
				if err != nil {
					return "", err
				}
				defer rc.Close()
				data, err := io.ReadAll(rc)
				return string(data), err
			}
			structureOf(t, r, "INBOX", 7, 1)

			// Refused once: found when asked again.
			srv.setRefuse(1)
			n := len(srv.commands())
			if got, err := get(2); err != nil || got != "INBOX 2" {
				t.Errorf("after one refusal: %q, %v", got, err)
			}
			want := []string{"UID FETCH", "EXAMINE", "UID FETCH"}
			if got := since(srv.commands(), n); !slices.Equal(got, want) {
				t.Errorf("after one refusal, sent %v, want %v", got, want)
			}

			// Refused every time: the refusal stands, after one more try.
			srv.setRefuse(2)
			n = len(srv.commands())
			if _, err := get(2); err == nil {
				t.Error("a read refused twice succeeded")
			}
			if got := since(srv.commands(), n); !slices.Equal(got, want) {
				t.Errorf("after two refusals, sent %v, want %v", got, want)
			}

			// The refusal came on a folder opened afresh, and nothing is
			// remembered after it.
			n = len(srv.commands())
			if got, err := get(1); err != nil || got != "INBOX 1" {
				t.Errorf("after a refusal: %q, %v", got, err)
			}
			if got := since(srv.commands(), n); !slices.Equal(got, []string{"EXAMINE", "UID FETCH"}) {
				t.Errorf("after a refusal, sent %v", got)
			}
			if n := srv.Connections(); n != 1 {
				t.Errorf("%d connections, want 1", n)
			}
		})
	}
}

// A read that finds nothing on a folder that was not opened afresh is not
// believed either.
func TestNothingFoundIsAskedAgain(t *testing.T) {
	srv := newLazyServer(t)
	srv.mu.Lock()
	// UID 3 was taken by a message that has gone; UID 4 is on its way, and
	// a session that opened the folder before it landed has not seen it.
	srv.folders["INBOX"].next = 5
	srv.mu.Unlock()
	r, _ := newReader(t, srv, "pw")
	structureOf(t, r, "INBOX", 7, 1)
	srv.mu.Lock()
	srv.folders["INBOX"].uids = append(srv.folders["INBOX"].uids, 4)
	srv.mu.Unlock()

	n := len(srv.commands())
	if got := structureOf(t, r, "INBOX", 7, 4); got != "INBOX 4" {
		t.Errorf("structure found the second time: %q", got)
	}
	if got := structureOf(t, r, "INBOX", 7, 3); got != "nothing" {
		t.Errorf("structure of a message that is gone: %q", got)
	}
	want := []string{"UID FETCH", "EXAMINE", "UID FETCH", "UID FETCH", "EXAMINE", "UID FETCH"}
	if got := since(srv.commands(), n); !slices.Equal(got, want) {
		t.Errorf("for structures, sent %v, want %v", got, want)
	}

	structureOf(t, r, "Archive", 9, 1)
	srv.mu.Lock()
	srv.folders["INBOX"].uids = slices.DeleteFunc(srv.folders["INBOX"].uids, func(u uint32) bool { return u == 4 })
	srv.mu.Unlock()
	structureOf(t, r, "INBOX", 7, 1) // the view now lacks 4 again
	srv.mu.Lock()
	srv.folders["INBOX"].uids = append(srv.folders["INBOX"].uids, 4)
	srv.mu.Unlock()
	n = len(srv.commands())
	if got := sectionOf(t, r, "INBOX", 7, 4); got != "INBOX 4" {
		t.Errorf("content found the second time: %q", got)
	}
	if got := sectionOf(t, r, "INBOX", 7, 3); got != "nothing" {
		t.Errorf("content of a message that is gone: %q", got)
	}
	if got := since(srv.commands(), n); !slices.Equal(got, want) {
		t.Errorf("for content, sent %v, want %v", got, want)
	}

	// On a folder opened afresh, nothing found is the answer.
	n = len(srv.commands())
	if got := structureOf(t, r, "INBOX", 7, 9); got != "nothing" {
		t.Errorf("structure of a message never delivered: %q", got)
	}
	if got := sectionOf(t, r, "INBOX", 7, 9); got != "nothing" {
		t.Errorf("content of a message never delivered: %q", got)
	}
	want = []string{"EXAMINE", "UID FETCH", "EXAMINE", "UID FETCH"}
	if got := since(srv.commands(), n); !slices.Equal(got, want) {
		t.Errorf("for a message never delivered, sent %v, want %v", got, want)
	}
}

// What one connection has open is not assumed of another.
func TestEachConnectionKnowsItsOwnFolder(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()

	// The first connection opens INBOX and is held by a section being
	// read; the second has to open INBOX for itself.
	held, err := r.Open(ctx, "INBOX", 7, 1, Section{})
	if err != nil {
		t.Fatal(err)
	}
	if got := structureOf(t, r, "INBOX", 7, 2); got != "INBOX 2" {
		t.Errorf("structure %q", got)
	}
	structureOf(t, r, "Archive", 9, 2)
	io.Copy(io.Discard, held)
	held.Close()

	// Both are back; the first, used last, still has INBOX open.
	if got := structureOf(t, r, "INBOX", 7, 2); got != "INBOX 2" {
		t.Errorf("structure %q", got)
	}
	// While it is held, the second, which has Archive open, opens INBOX.
	held, err = r.Open(ctx, "INBOX", 7, 1, Section{})
	if err != nil {
		t.Fatal(err)
	}
	if got := sectionOf(t, r, "INBOX", 7, 2); got != "INBOX 2" {
		t.Errorf("content %q", got)
	}
	held.Close()

	if n := srv.Connections(); n != 2 {
		t.Fatalf("%d connections, want 2", n)
	}
	first := []string{"EXAMINE", "UID FETCH", "UID FETCH", "UID FETCH"}
	second := []string{"EXAMINE", "UID FETCH", "EXAMINE", "UID FETCH", "EXAMINE", "UID FETCH"}
	if got := srv.commandsOn(0); !slices.Equal(got, first) {
		t.Errorf("the first connection sent %v, want %v", got, first)
	}
	if got := srv.commandsOn(1); !slices.Equal(got, second) {
		t.Errorf("the second connection sent %v, want %v", got, second)
	}
}

// A listing of a folder that fails leaves the folder forgotten, as any
// failed command does.
func TestAFailedListingForgetsTheFolder(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	ctx := context.Background()
	structureOf(t, r, "INBOX", 7, 1)
	srv.setRefuse(1)
	if _, err := r.Contents(ctx, "INBOX"); err == nil {
		t.Fatal("a refused listing succeeded")
	}
	n := len(srv.commands())
	structureOf(t, r, "INBOX", 7, 1)
	if got := since(srv.commands(), n); !slices.Equal(got, []string{"EXAMINE", "UID FETCH"}) {
		t.Errorf("after a refused listing, sent %v", got)
	}
}

// A read that finds nothing on a folder that was not opened afresh is
// checked even when the connection breaks straight after: on a new one.
func TestNothingFoundOnABrokenConnectionIsChecked(t *testing.T) {
	for _, read := range []string{"structure", "content"} {
		t.Run(read, func(t *testing.T) {
			srv := newLazyServer(t)
			srv.mu.Lock()
			srv.folders["INBOX"].next = 5
			srv.mu.Unlock()
			r, _ := newReader(t, srv, "pw")
			structureOf(t, r, "INBOX", 7, 1)
			srv.mu.Lock()
			srv.folders["INBOX"].uids = append(srv.folders["INBOX"].uids, 4)
			srv.hangUp = true
			srv.mu.Unlock()
			got := ""
			if read == "structure" {
				got = structureOf(t, r, "INBOX", 7, 4)
			} else {
				got = sectionOf(t, r, "INBOX", 7, 4)
			}
			if got != "INBOX 4" {
				t.Errorf("%s %q", read, got)
			}
			if n := srv.Connections(); n != 2 {
				t.Errorf("%d connections, want 2", n)
			}
		})
	}
}

// A kept connection that the server has dropped is replaced when a read
// skips opening the folder, as when it does not.
func TestADroppedConnectionIsReplaced(t *testing.T) {
	srv := newLazyServer(t)
	r, _ := newReader(t, srv, "pw")
	structureOf(t, r, "INBOX", 7, 1)
	// Many times over. The client library may report a read as failed a
	// moment before it reports the connection as closed, and a reader that
	// went by the second alone was caught in between about once in forty.
	const rounds = 40
	for range rounds {
		srv.drop()
		if got := sectionOf(t, r, "INBOX", 7, 2); got != "INBOX 2" {
			t.Fatalf("content after a drop: %q", got)
		}
	}
	srv.drop()
	if got := structureOf(t, r, "INBOX", 7, 2); got != "INBOX 2" {
		t.Errorf("structure after a drop: %q", got)
	}
	if n := srv.Connections(); n != rounds+2 {
		t.Errorf("%d connections, want %d", n, rounds+2)
	}
}

// Some servers answer a fetch of a message that has gone since the folder
// was opened with an empty section, then OK or NO. On a folder that was
// not opened afresh that is not believed: the folder is opened again and
// the message found missing, once.
func TestAnEmptySectionOfAMessageGoneIsNotContent(t *testing.T) {
	for _, status := range []string{"NO", "OK"} {
		t.Run(status, func(t *testing.T) {
			srv := newLazyServer(t)
			r, _ := newReader(t, srv, "pw")
			structureOf(t, r, "INBOX", 7, 1)
			srv.mu.Lock()
			srv.goneAs = status
			srv.folders["INBOX"].uids = []uint32{1}
			srv.mu.Unlock()

			n := len(srv.commands())
			rc, err := r.Open(context.Background(), "INBOX", 7, 2, Section{})
			if err == nil {
				data, err := io.ReadAll(rc)
				t.Errorf("a message that is gone gave %q, %v, closing: %v", data, err, rc.Close())
			} else if !errors.Is(err, ErrNoMessage) {
				t.Errorf("a message that is gone: %v", err)
			}
			want := []string{"UID FETCH", "EXAMINE", "UID FETCH"}
			if got := since(srv.commands(), n); !slices.Equal(got, want) {
				t.Errorf("sent %v, want %v", got, want)
			}
			if got := sectionOf(t, r, "INBOX", 7, 1); got != "INBOX 1" {
				t.Errorf("after a message that is gone: %q", got)
			}
		})
	}
}

// A section that really is empty is empty when asked again, and is read
// as empty.
func TestAnEmptySectionIsRead(t *testing.T) {
	srv := newLazyServer(t)
	srv.blank = map[uint32]bool{2: true}
	r, _ := newReader(t, srv, "pw")
	n := len(srv.commands())
	if got := sectionOf(t, r, "INBOX", 7, 2); got != "" {
		t.Errorf("on a folder opened afresh: %q", got)
	}
	if got := since(srv.commands(), n); !slices.Equal(got, []string{"EXAMINE", "UID FETCH"}) {
		t.Errorf("on a folder opened afresh, sent %v", got)
	}
	n = len(srv.commands())
	if got := sectionOf(t, r, "INBOX", 7, 2); got != "" {
		t.Errorf("on a folder that was open: %q", got)
	}
	if got := since(srv.commands(), n); !slices.Equal(got, []string{"UID FETCH", "EXAMINE", "UID FETCH"}) {
		t.Errorf("on a folder that was open, sent %v", got)
	}
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}
