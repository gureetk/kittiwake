package imapread

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// patience bounds how long a test waits for something that should happen
// at once, generously, for busy machines.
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

type server interface {
	Addr() string
	TLSConfig() *tls.Config
}

func newReader(t *testing.T, srv server, password string) (*Reader, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	r, err := New(Options{
		Account:   "test",
		Addr:      srv.Addr(),
		Username:  imaptest.Username,
		Password:  func() (string, error) { return password, nil },
		Logger:    slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		TLSConfig: srv.TLSConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.commandTimeout = patience
	r.dialTimeout = patience
	t.Cleanup(r.Close)
	return r, logs
}

const multipart = "From: Alice <alice@example.org>\r\n" +
	"To: User <user@example.org>\r\n" +
	"Subject: Holiday photos\r\n" +
	"Message-ID: <photos@example.org>\r\n" +
	"Date: Tue, 3 Nov 2026 10:00:00 +0100\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=\"b1\"\r\n" +
	"\r\n" +
	"--b1\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Here they are.\r\n" +
	"--b1\r\n" +
	"Content-Type: image/png; name=\"beach.png\"\r\n" +
	"Content-Disposition: attachment; filename=\"beach.png\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"iVBORw0KGgo=\r\n" +
	"--b1--\r\n"

func TestFolders(t *testing.T) {
	srv := imaptest.NewServer(t, imaptest.WithCaps(imap.CapListExtended, imap.CapSpecialUse))
	srv.CreateSpecialFolder("Sent", imap.MailboxAttrSent)
	srv.CreateSpecialFolder("Bin", imap.MailboxAttrTrash)
	srv.CreateFolder("Projects/Garden")
	srv.Subscribe("INBOX")
	srv.Subscribe("Sent")
	r, _ := newReader(t, srv, imaptest.Password)

	folders, err := r.Folders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]Folder)
	for _, f := range folders {
		byName[f.Name] = f
	}
	want := map[string]Folder{
		"INBOX":           {Name: "INBOX", Delimiter: "/", Subscribed: true, Selectable: true},
		"Sent":            {Name: "Sent", Delimiter: "/", Subscribed: true, Selectable: true, SpecialUse: `\Sent`},
		"Bin":             {Name: "Bin", Delimiter: "/", Selectable: true, SpecialUse: `\Trash`},
		"Projects/Garden": {Name: "Projects/Garden", Delimiter: "/", Selectable: true},
	}
	for name, w := range want {
		if got := byName[name]; got != w {
			t.Errorf("%s: got %+v, want %+v", name, got, w)
		}
	}
	if p, ok := byName["Projects"]; ok && p.Selectable {
		t.Errorf("the parent folder is listed as holding mail: %+v", p)
	}
}

// A server without LIST-EXTENDED cannot say what is subscribed, so every
// folder counts as subscribed.
func TestFoldersOnAPlainServer(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.CreateFolder("Archive")
	r, _ := newReader(t, srv, imaptest.Password)
	folders, err := r.Folders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 2 {
		t.Fatalf("folders %+v", folders)
	}
	for _, f := range folders {
		if !f.Subscribed || !f.Selectable || f.SpecialUse != "" {
			t.Errorf("folder %+v", f)
		}
	}
}

// An IMAP4rev2 server that does not offer SPECIAL-USE need not know it as
// a LIST option, and is not asked for it. It names special folders unasked.
func TestFoldersOnAnIMAP4rev2Server(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send("* OK [CAPABILITY IMAP4rev2 AUTH=PLAIN] ready")
		c.Serve(func(name, args string) []string {
			switch name {
			case "AUTHENTICATE":
				return []string{"{tag} OK [CAPABILITY IMAP4rev2] logged in"}
			case "LIST":
				if strings.Contains(strings.ToUpper(args), "SPECIAL-USE") {
					return []string{"{tag} BAD unknown option"}
				}
				return []string{`* LIST (\Subscribed) "/" INBOX`, `* LIST (\Subscribed \Sent) "/" Sent`, "{tag} OK done"}
			}
			return nil
		})
	})
	r, _ := newReader(t, srv, "pw")
	folders, err := r.Folders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 2 || folders[1].Name != "Sent" || folders[1].SpecialUse != `\Sent` || !folders[1].Subscribed {
		t.Errorf("folders %+v", folders)
	}
}

func TestStatusesAndContents(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.CreateFolder("Archive")
	one := srv.Deliver("INBOX")
	two := srv.Deliver("INBOX")
	srv.SetFlags("INBOX", one, imap.FlagSeen, "$Work")
	r, _ := newReader(t, srv, imaptest.Password)
	ctx := context.Background()

	st, err := r.Statuses(ctx, []string{"INBOX", "Archive", "Gone"})
	if err != nil {
		t.Fatal(err)
	}
	if got := st["INBOX"]; got.Messages != 2 || got.Unseen != 1 || got.UIDNext != two+1 || got.UIDValidity == 0 {
		t.Errorf("inbox status %+v", got)
	}
	if got := st["Archive"]; got.Messages != 0 {
		t.Errorf("archive status %+v", got)
	}
	if _, ok := st["Gone"]; ok {
		t.Error("a folder that does not exist has a status")
	}

	c, err := r.Contents(ctx, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if c.UIDValidity != st["INBOX"].UIDValidity || len(c.Flags) != 2 {
		t.Fatalf("contents %+v", c)
	}
	if f := c.Flags[one]; !slices.Contains(f, `\Seen`) || !slices.ContainsFunc(f, func(k string) bool { return strings.EqualFold(k, "$Work") }) {
		t.Errorf("flags of %d: %q", one, f)
	}
	if f := c.Flags[two]; len(f) != 0 {
		t.Errorf("flags of %d: %q", two, f)
	}
	empty, err := r.Contents(ctx, "Archive")
	if err != nil || len(empty.Flags) != 0 {
		t.Errorf("empty folder: %+v, %v", empty, err)
	}
	if _, err := r.Contents(ctx, "Gone"); !errors.Is(err, ErrNoFolder) {
		t.Errorf("missing folder: %v", err)
	}
}

func TestHeaders(t *testing.T) {
	srv := imaptest.NewServer(t)
	uid := srv.DeliverMessage("INBOX", multipart)
	r, _ := newReader(t, srv, imaptest.Password)
	ctx := context.Background()
	c, err := r.Contents(ctx, "INBOX")
	if err != nil {
		t.Fatal(err)
	}

	headers, err := r.Headers(ctx, "INBOX", c.UIDValidity, []uint32{uid, uid + 10}, []string{"Subject", "Message-ID", "References"})
	if err != nil {
		t.Fatal(err)
	}
	if len(headers) != 1 {
		t.Fatalf("%d headers, want 1", len(headers))
	}
	h := headers[0]
	if h.UID != uid || h.Size != int64(len(multipart)) || h.Received.IsZero() {
		t.Errorf("header %+v", h)
	}
	text := string(h.Fields)
	if !strings.Contains(text, "Subject: Holiday photos") || !strings.Contains(text, "Message-ID: <photos@example.org>") {
		t.Errorf("fields %q", text)
	}
	if strings.Contains(text, "From:") || strings.Contains(text, "Here they are") {
		t.Errorf("fields hold more than was asked for: %q", text)
	}

	if _, err := r.Headers(ctx, "INBOX", c.UIDValidity+1, []uint32{uid}, []string{"Subject"}); !errors.Is(err, ErrRenumbered) {
		t.Errorf("with the wrong UIDVALIDITY: %v", err)
	}
}

func TestStructureAndSections(t *testing.T) {
	srv := imaptest.NewServer(t)
	uid := srv.DeliverMessage("INBOX", multipart)
	r, _ := newReader(t, srv, imaptest.Password)
	ctx := context.Background()
	c, err := r.Contents(ctx, "INBOX")
	if err != nil {
		t.Fatal(err)
	}

	bs, err := r.Structure(ctx, "INBOX", c.UIDValidity, uid)
	if err != nil {
		t.Fatal(err)
	}
	mp, ok := bs.(*imap.BodyStructureMultiPart)
	if !ok || len(mp.Children) != 2 || mp.Subtype != "mixed" {
		t.Fatalf("structure %#v", bs)
	}
	if img, ok := mp.Children[1].(*imap.BodyStructureSinglePart); !ok || img.Filename() != "beach.png" || img.Encoding != "base64" {
		t.Errorf("second part %#v", mp.Children[1])
	}
	if gone, err := r.Structure(ctx, "INBOX", c.UIDValidity, uid+5); err != nil || gone != nil {
		t.Errorf("structure of a missing message: %v, %v", gone, err)
	}

	read := func(s Section) string {
		t.Helper()
		rc, err := r.Open(ctx, "INBOX", c.UIDValidity, uid, s)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := read(Section{}); got != multipart {
		t.Errorf("whole message %q", got)
	}
	if got := read(Section{Part: []int{1}}); got != "Here they are." {
		t.Errorf("first part %q", got)
	}
	if got := read(Section{Part: []int{2}}); got != "iVBORw0KGgo=" {
		t.Errorf("second part %q", got)
	}
	if got := read(Section{Part: []int{2}, Specifier: imap.PartSpecifierMIME}); !strings.Contains(got, "Content-Type: image/png") {
		t.Errorf("second part's header %q", got)
	}
	if got := read(Section{Offset: 6, Length: 5}); got != "Alice" {
		t.Errorf("part of the message %q", got)
	}
	if _, err := r.Open(ctx, "INBOX", c.UIDValidity, uid+5, Section{}); !errors.Is(err, ErrNoMessage) {
		t.Errorf("a missing message: %v", err)
	}

	// Reading the content left the message unread.
	after, err := r.Contents(ctx, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if f := after.Flags[uid]; slices.Contains(f, `\Seen`) {
		t.Errorf("reading the message marked it seen: %q", f)
	}
	// Everything went over one connection.
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

// A section that is not read to the end costs its connection, and nothing
// else.
func TestSectionClosedEarly(t *testing.T) {
	srv := imaptest.NewServer(t)
	uid := srv.DeliverMessage("INBOX", multipart)
	r, _ := newReader(t, srv, imaptest.Password)
	ctx := context.Background()
	rc, err := r.Open(ctx, "INBOX", 0, uid, Section{})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatal(err)
	}
	rc.Close()
	rc.Close() // twice is harmless
	if _, err := r.Contents(ctx, "INBOX"); err != nil {
		t.Fatalf("after a section closed early: %v", err)
	}
	if n := srv.Connections(); n != 2 {
		t.Errorf("%d connections, want 2", n)
	}
}

// A section that stops short of the size the server announced, because
// the connection ended, is a failure and not the end of the section. So is
// one whose fetch the server then refuses.
func TestASectionCutShortIsAFailure(t *testing.T) {
	for _, end := range []string{"hang up", "refuse"} {
		t.Run(end, func(t *testing.T) {
			srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
				c.Send(scriptedGreeting)
				c.Serve(func(name, args string) []string {
					switch name {
					case "AUTHENTICATE":
						return []string{"{tag} OK [CAPABILITY IMAP4rev1] logged in"}
					case "EXAMINE":
						return []string{"* 1 EXISTS", "* OK [UIDVALIDITY 7] ok", "* OK [UIDNEXT 2] ok", "{tag} OK [READ-ONLY] done"}
					case "UID FETCH":
						if end == "refuse" {
							return []string{"* 1 FETCH (UID 1 BODY[] {10}", "0123456789)", "{tag} NO cannot"}
						}
						c.Send("* 1 FETCH (UID 1 BODY[] {40}", "0123456789")
						c.Close()
						return []string{}
					}
					return nil
				})
			})
			r, _ := newReader(t, srv, "pw")
			rc, err := r.Open(context.Background(), "INBOX", 7, 1, Section{})
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(rc)
			cerr := rc.Close()
			if end == "hang up" && err == nil {
				t.Errorf("read %q of 40 bytes, and no error", data)
			}
			if end == "refuse" && (err != nil || cerr == nil) {
				t.Errorf("read %q, %v; closing: %v", data, err, cerr)
			}
		})
	}
}

func TestSearch(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.Deliver("INBOX")
	photos := srv.DeliverMessage("INBOX", multipart)
	r, _ := newReader(t, srv, imaptest.Password)
	got, err := r.Search(context.Background(), "INBOX", 0, &imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: "holiday"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []uint32{photos}) {
		t.Errorf("search found %v, want %d", got, photos)
	}
}

// readOnly lists the commands the reader may send. None of them changes
// the mailbox.
var readOnly = []string{"CAPABILITY", "AUTHENTICATE", "LOGIN", "LIST", "STATUS", "EXAMINE", "UID FETCH", "UID SEARCH", "GETQUOTAROOT", "LOGOUT"}

// The reader never changes the mailbox: it sends no other commands, and it
// fetches content only with BODY.PEEK, which leaves \Seen alone.
func TestReadOnly(t *testing.T) {
	srv := imaptest.NewServer(t, imaptest.WithCaps(imap.CapListExtended, imap.CapSpecialUse))
	srv.CreateSpecialFolder("Sent", imap.MailboxAttrSent)
	uid := srv.DeliverMessage("INBOX", multipart)
	r, _ := newReader(t, srv, imaptest.Password)
	ctx := context.Background()

	if _, err := r.Folders(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Statuses(ctx, []string{"INBOX", "Sent"}); err != nil {
		t.Fatal(err)
	}
	c, err := r.Contents(ctx, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Headers(ctx, "INBOX", c.UIDValidity, []uint32{uid}, []string{"Subject"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Structure(ctx, "INBOX", c.UIDValidity, uid); err != nil {
		t.Fatal(err)
	}
	for _, s := range []Section{{}, {Part: []int{1}}, {Specifier: imap.PartSpecifierText}, {Length: 10}} {
		rc, err := r.Open(ctx, "INBOX", c.UIDValidity, uid, s)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, rc)
		rc.Close()
	}
	if _, err := r.Search(ctx, "INBOX", 0, &imap.SearchCriteria{Body: []string{"photos"}}); err != nil {
		t.Fatal(err)
	}
	r.Close()

	for _, cmd := range srv.Commands() {
		if !slices.Contains(readOnly, cmd) {
			t.Errorf("the reader sent %s", cmd)
		}
	}
	// Every command line the client sent; the server's answers have BODY[
	// without PEEK, which is correct for them.
	for _, line := range regexp.MustCompile(`(?m)^T[0-9]+ UID FETCH .*$`).FindAllString(srv.Transcript(), -1) {
		if strings.Contains(strings.ToUpper(line), "BODY[") {
			t.Errorf("a fetch that would mark the message seen: %s", line)
		}
	}
	if !slices.Contains(srv.Commands(), "EXAMINE") || slices.Contains(srv.Commands(), "SELECT") {
		t.Errorf("folders were not opened read-only: %v", srv.Commands())
	}
}

// Kept connections are used again, at most two are open at once, and one
// that the server dropped is replaced without the caller noticing.
func TestConnections(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.Deliver("INBOX")
	r, _ := newReader(t, srv, imaptest.Password)
	ctx := context.Background()
	for range 3 {
		if _, err := r.Contents(ctx, "INBOX"); err != nil {
			t.Fatal(err)
		}
	}
	if n := srv.Connections(); n != 1 {
		t.Fatalf("%d connections for work done one after another, want 1", n)
	}

	srv.DropConnections()
	if _, err := r.Contents(ctx, "INBOX"); err != nil {
		t.Fatalf("after the server dropped the connection: %v", err)
	}
	srv.DropConnections()
	rc, err := r.Open(ctx, "INBOX", 0, 1, Section{})
	if err != nil {
		t.Fatalf("reading a message after the server dropped the connection: %v", err)
	}
	io.Copy(io.Discard, rc)
	rc.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.Contents(ctx, "INBOX")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := srv.Connections(); n > 4 {
		t.Errorf("%d connections in all; at most 2 at a time were allowed", n)
	}

	// A connection unused for longer than the idle time is not used again.
	r.mu.Lock()
	for _, c := range r.idle {
		c.lastUsed = time.Now().Add(-2 * r.idleTimeout)
	}
	r.mu.Unlock()
	before := srv.Connections()
	if _, err := r.Contents(ctx, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if srv.Connections() != before+1 {
		t.Error("a stale connection was used again")
	}
}

// After a refused login, the reader does not try again for a while, however
// often it is asked.
func TestRefusedLoginIsNotRepeated(t *testing.T) {
	srv := imaptest.NewServer(t)
	r, logs := newReader(t, srv, "wrong password")
	ctx := context.Background()
	for range 5 {
		if _, err := r.Folders(ctx); err == nil {
			t.Fatal("a wrong password was accepted")
		}
	}
	if n := srv.Logins(); n != 1 {
		t.Fatalf("%d logins, want 1", n)
	}
	if !strings.Contains(logs.String(), "refused the login") {
		t.Errorf("the refusal was not logged:\n%s", logs)
	}
	if strings.Contains(logs.String(), "wrong password") {
		t.Errorf("the password is in the log:\n%s", logs)
	}

	// Once the pause is over, it tries again.
	r.logins.mu.Lock()
	r.logins.quietTill = time.Now()
	r.opts.Password = func() (string, error) { return imaptest.Password, nil }
	r.logins.mu.Unlock()
	if _, err := r.Folders(ctx); err != nil {
		t.Fatalf("after the pause: %v", err)
	}
}

// Listing a large folder may take longer than one command may, as long
// as the listing keeps arriving.
func TestContentsOfALargeFolder(t *testing.T) {
	const limit = time.Second
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready")
		c.Serve(func(name, args string) []string {
			switch name {
			case "AUTHENTICATE":
				return []string{"{tag} OK [CAPABILITY IMAP4rev1] logged in"}
			case "EXAMINE":
				return []string{"* 2000 EXISTS", "* OK [UIDVALIDITY 7] ok", "* OK [UIDNEXT 2001] ok", "{tag} OK [READ-ONLY] done"}
			case "UID FETCH":
				for uid := 1; uid <= 2000; uid++ {
					c.Send(fmt.Sprintf("* %d FETCH (UID %d FLAGS (\\Seen))", uid, uid))
					if uid%500 == 0 {
						time.Sleep(limit * 3 / 10)
					}
				}
			}
			return nil
		})
	})
	r, _ := newReader(t, srv, "pw")
	r.commandTimeout = limit
	started := time.Now()
	c, err := r.Contents(context.Background(), "INBOX")
	if err != nil {
		t.Fatalf("after %s: %v", time.Since(started).Round(time.Millisecond), err)
	}
	if len(c.Flags) != 2000 {
		t.Errorf("%d messages listed, want 2000", len(c.Flags))
	}
	if took := time.Since(started); took < limit {
		t.Fatalf("the listing took %s, so the limit of %s was not tested", took, limit)
	}
}

func TestTimeLimit(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.Deliver("INBOX")
	r, _ := newReader(t, srv, imaptest.Password)
	if _, err := r.Folders(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.commandTimeout = 100 * time.Millisecond
	r.mu.Lock()
	idle := r.idle
	r.idle = nil // so that the shorter limit applies to a new connection
	r.mu.Unlock()
	for _, c := range idle {
		c.Close()
	}
	release := srv.Hold()
	defer release()
	started := time.Now()
	_, err := r.Contents(context.Background(), "INBOX")
	if err == nil {
		t.Fatal("a server that does not answer was not given up on")
	}
	if took := time.Since(started); took > patience {
		t.Fatalf("giving up took %s", took)
	}
}

// An answer that the client library cannot make sense of ends the
// connection, and the library's account of it can quote a piece of the
// answer, which is mail content. That account must not reach the caller.
func TestKeepsAnUnreadableAnswerOutOfErrors(t *testing.T) {
	answers := []string{
		`* 1 FETCH (UID 1 FLAGS () INTERNALDATE "03-Nov-2026 10:00:00 +0000" RFC822.SIZE 10 BODY[HEADER.FIELDS (SUBJECT)] S3cretWord)`,
		`* 1 FETCH (UID 1 S3cretWord`,
		`* 1 FETCH (UID 1 BODY[HEADER.FIELDS (SUBJECT)] {5}` + "\r\nS3cre" + `S3cretWord)`,
	}
	for _, answer := range answers {
		srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
			c.Send("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready")
			c.Serve(func(name, args string) []string {
				switch name {
				case "AUTHENTICATE":
					return []string{"{tag} OK [CAPABILITY IMAP4rev1] logged in"}
				case "EXAMINE":
					return []string{"* 1 EXISTS", "* OK [UIDVALIDITY 7] ok", "* OK [UIDNEXT 2] ok", "{tag} OK [READ-ONLY] done"}
				case "UID FETCH":
					return []string{answer, "{tag} OK done"}
				}
				return nil
			})
		})
		r, logs := newReader(t, srv, "pw")
		_, err := r.Headers(context.Background(), "INBOX", 7, []uint32{1}, []string{"Subject"})
		if err == nil {
			t.Errorf("after %s: no error", answer)
			continue
		}
		for _, text := range []string{err.Error(), logs.String()} {
			if strings.Contains(strings.ToLower(text), "s3cret") {
				t.Errorf("after %s: %q", answer, text)
			}
		}
	}
}

func TestQuotas(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN QUOTA] ready")
		c.Serve(func(name, args string) []string {
			switch name {
			case "AUTHENTICATE":
				return []string{"{tag} OK [CAPABILITY IMAP4rev1 QUOTA] logged in"}
			case "GETQUOTAROOT":
				return []string{
					`* QUOTAROOT INBOX "User quota"`,
					`* QUOTA "User quota" (STORAGE 1024 5120 MESSAGE 12 1000)`,
					"{tag} OK done",
				}
			}
			return nil
		})
	})
	r, _ := newReader(t, srv, "pw")
	got, err := r.Quotas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Quota{{Root: "User quota", Resource: "MESSAGE", Usage: 12, Limit: 1000}, {Root: "User quota", Resource: "STORAGE", Usage: 1024, Limit: 5120}}
	if !slices.Equal(got, want) {
		t.Errorf("quotas %+v", got)
	}

	plain := imaptest.NewServer(t)
	r, _ = newReader(t, plain, imaptest.Password)
	if _, err := r.Quotas(context.Background()); !errors.Is(err, ErrNoQuota) {
		t.Errorf("without QUOTA: %v", err)
	}
}

// A reader set apart has connections of its own: work given to it goes on
// while every connection of the reader it came from is in use, and the
// other way round.
func TestAReaderSetApart(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.Deliver("INBOX")
	r, _ := newReader(t, srv, imaptest.Password)
	apart := r.Apart(1)
	t.Cleanup(apart.Close)
	// Long enough for anything that is going to happen, and not for ever.
	ctx, done := context.WithTimeout(context.Background(), 20*time.Second)
	defer done()
	soon := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, 200*time.Millisecond) }

	// A message being read holds its connection until it has been read,
	// and read to the end it leaves the connection fit for more.
	hold := func(from *Reader) (release func()) {
		t.Helper()
		rc, err := from.Open(ctx, "INBOX", 0, 1, Section{})
		if err != nil {
			t.Fatal(err)
		}
		return func() {
			io.Copy(io.Discard, rc)
			rc.Close()
		}
	}
	one, two := hold(r), hold(r)
	short, cancel := soon()
	if _, err := r.Folders(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a third piece of work on a reader with both connections in use: %v", err)
	}
	cancel()
	if _, err := apart.Contents(ctx, "INBOX"); err != nil {
		t.Fatalf("the reader set apart, with the other's connections in use: %v", err)
	}
	if n := srv.Connections(); n != 3 {
		t.Errorf("%d connections, want the two in use and one apart", n)
	}

	three := hold(apart)
	one()
	two()
	short, cancel = soon()
	if _, err := apart.Folders(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second piece of work on a reader with its one connection in use: %v", err)
	}
	cancel()
	if _, err := r.Folders(ctx); err != nil {
		t.Fatalf("the first reader, with the other's connection in use: %v", err)
	}
	three()
	if n := srv.Connections(); n != 3 {
		t.Errorf("%d connections in all, want 3", n)
	}

	// Each is closed for itself.
	r.Close()
	if _, err := r.Folders(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("the first reader after it was closed: %v", err)
	}
	if _, err := apart.Folders(ctx); err != nil {
		t.Errorf("the reader set apart after the first was closed: %v", err)
	}
}

// Two readers of one mailbox do not try a refused login twice as often.
func TestReadersSetApartShareARefusal(t *testing.T) {
	srv := imaptest.NewServer(t)
	r, _ := newReader(t, srv, "wrong password")
	apart := r.Apart(1)
	t.Cleanup(apart.Close)
	ctx := context.Background()
	if _, err := r.Folders(ctx); err == nil {
		t.Fatal("a wrong password was accepted")
	}
	for range 3 {
		if _, err := apart.Folders(ctx); err == nil || !strings.Contains(err.Error(), "not logging in again yet") {
			t.Fatalf("the reader set apart, after the other's login was refused: %v", err)
		}
	}
	if n := srv.Logins(); n != 1 {
		t.Fatalf("%d logins, want 1", n)
	}

	// And a login that works is good news for both.
	r.logins.mu.Lock()
	r.logins.quietTill = time.Now()
	r.logins.mu.Unlock()
	apart.opts.Password = func() (string, error) { return imaptest.Password, nil }
	if _, err := apart.Folders(ctx); err != nil {
		t.Fatalf("after the pause: %v", err)
	}
	r.logins.mu.Lock()
	refusals := r.logins.refusals
	r.logins.mu.Unlock()
	if refusals != 0 {
		t.Errorf("%d refusals still counted after a login that worked", refusals)
	}
}

// A login that works ends the pause after a refusal, even one that was
// under way when the refusal came: the password has been put right since.
func TestALoginThatWorksEndsThePause(t *testing.T) {
	srv := imaptest.NewServer(t)
	r, _ := newReader(t, srv, imaptest.Password)
	asked := make(chan struct{})
	release := make(chan struct{})
	r.opts.Password = func() (string, error) {
		close(asked)
		<-release
		return imaptest.Password, nil
	}
	apart := r.Apart(1)
	t.Cleanup(apart.Close)
	apart.opts.Password = func() (string, error) { return "wrong password", nil }
	ctx := context.Background()

	done := make(chan error, 1)
	go func() {
		_, err := r.Folders(ctx)
		done <- err
	}()
	<-asked
	if _, err := apart.Folders(ctx); err == nil {
		t.Fatal("a wrong password was accepted")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the login under way: %v", err)
	}

	later := r.Apart(1)
	t.Cleanup(later.Close)
	later.opts.Password = func() (string, error) { return imaptest.Password, nil }
	if _, err := later.Folders(ctx); err != nil {
		t.Errorf("a login after one that worked: %v", err)
	}
	if n := srv.Logins(); n != 3 {
		t.Errorf("%d logins, want 3", n)
	}
}
