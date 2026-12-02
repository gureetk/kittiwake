package jmapmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/imaptest"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/mailsync"
	"github.com/gureetk/kittiwake/internal/smtpsend"
	"github.com/gureetk/kittiwake/internal/smtptest"
	"github.com/gureetk/kittiwake/internal/store"
)

// The messages the fixture delivers. Each is synthetic.
var (
	plainMsg = "From: Alice Example <alice@example.org>\r\n" +
		"To: User <user@example.org>, \"Bob, Jr.\" <bob@example.org>\r\n" +
		"Cc: Team: carol@example.org, dave@example.org;\r\n" +
		"Subject: =?iso-8859-1?q?Caf=E9_on_Friday?=\r\n" +
		"Message-ID: <plain@example.org>\r\n" +
		"Date: Tue, 3 Nov 2026 10:00:00 +0100 (CET)\r\n" +
		"X-Mailer: Synthetic 1.0\r\n" +
		"List-Unsubscribe: <mailto:leave@example.org>, <https://example.org/leave>\r\n" +
		"\r\n" +
		"Shall we meet at the café?\r\nSee you.\r\n"

	replyMsg = "From: User <user@example.org>\r\n" +
		"To: Alice Example <alice@example.org>\r\n" +
		"Subject: Re: Café on Friday\r\n" +
		"Message-ID: <reply@example.org>\r\n" +
		"In-Reply-To: <plain@example.org>\r\n" +
		"References: <plain@example.org>\r\n" +
		"Date: Tue, 3 Nov 2026 11:00:00 +0000\r\n" +
		"Content-Type: text/plain; charset=windows-1251\r\n" +
		"\r\n" +
		"\xcf\xf0\xe8\xe2\xe5\xf2\r\n"

	alternativeMsg = "From: News <news@example.org>\r\n" +
		"To: user@example.org\r\n" +
		"Subject: Newsletter\r\n" +
		"Message-ID: <news@example.org>\r\n" +
		"Date: Wed, 4 Nov 2026 08:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=\"alt\"\r\n" +
		"\r\n" +
		"--alt\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n" +
		"\r\n" +
		"Plain news =E2=80=94 with a dash.\r\n" +
		"--alt\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<html><head><style>p{}</style></head><body><p>HTML &amp; news</p></body></html>\r\n" +
		"--alt--\r\n"

	attachment    = []byte("\x89PNG\r\n\x1a\nnot really a picture")
	attachmentMsg = "From: Alice Example <alice@example.org>\r\n" +
		"To: user@example.org\r\n" +
		"Subject: Photos\r\n" +
		"Message-ID: <photos@example.org>\r\n" +
		"Date: Thu, 5 Nov 2026 09:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n" +
		"\r\n" +
		"--mix\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Here is the photo.\r\n" +
		"--mix\r\n" +
		"Content-Type: image/png; name=\"beach.png\"\r\n" +
		"Content-Disposition: attachment; filename=\"beach.png\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"X-Part-Note: synthetic\r\n" +
		"\r\n" +
		base64.StdEncoding.EncodeToString(attachment) + "\r\n" +
		"--mix--\r\n"

	relatedMsg = "From: Shop <shop@example.org>\r\n" +
		"To: user@example.org\r\n" +
		"Subject: Your order\r\n" +
		"Message-ID: <order@example.org>\r\n" +
		"Date: Fri, 6 Nov 2026 09:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/related; boundary=\"rel\"\r\n" +
		"\r\n" +
		"--rel\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<p>Thanks <img src=\"cid:logo@example.org\"></p>\r\n" +
		"--rel\r\n" +
		"Content-Type: image/gif\r\n" +
		"Content-ID: <logo@example.org>\r\n" +
		"Content-Disposition: inline\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		"R0lGODlhAQABAAAAACw=\r\n" +
		"--rel--\r\n"
)

type fixture struct {
	t        *testing.T
	imap     *imaptest.Server
	idx      *store.Account
	sync     *mailsync.Syncer
	srv      *jmap.Server
	http     *httptest.Server
	acct     string
	password string
	uids     map[string]uint32
	logs     *logBuffer
	stale    atomic.Int64
	reader   *imapread.Reader
	smtp     *smtptest.Server
	src      *Source
	index    string // the index file

	changedMu sync.Mutex
	changed   []string // folders Email/set asked to have synced
}

// fixtureOptions changes what newFixture makes.
type fixtureOptions struct {
	writable bool        // give the account a writer
	sending  bool        // and a sender, to an SMTP test server
	caps     []imap.Cap  // more server capabilities
	limits   jmap.Limits // the server's, if not the default
}

// newWritableFixture is newFixture with a writer, on a server with caps
// beyond those newFixture gives.
func newWritableFixture(t *testing.T, caps ...imap.Cap) *fixture {
	return newFixtureWith(t, fixtureOptions{writable: true, caps: caps})
}

// changedFolders returns the folders Email/set asked to have synced.
func (f *fixture) changedFolders() []string {
	f.changedMu.Lock()
	defer f.changedMu.Unlock()
	return append([]string(nil), f.changed...)
}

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

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, fixtureOptions{})
}

func newFixtureWith(t *testing.T, opts fixtureOptions) *fixture {
	t.Helper()
	f := &fixture{t: t, logs: &logBuffer{}, uids: map[string]uint32{}}
	logger := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.imap = imaptest.NewServer(t, imaptest.WithCaps(append([]imap.Cap{imap.CapListExtended, imap.CapSpecialUse}, opts.caps...)...))
	f.imap.CreateSpecialFolder("Sent", imap.MailboxAttrSent)
	f.imap.CreateFolder("Projects/Garden")
	f.imap.Subscribe("INBOX")
	day := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	f.uids["plain"] = f.imap.DeliverAt("INBOX", plainMsg, day)
	f.uids["alternative"] = f.imap.DeliverAt("INBOX", alternativeMsg, day.Add(24*time.Hour))
	f.uids["attachment"] = f.imap.DeliverAt("INBOX", attachmentMsg, day.Add(48*time.Hour))
	f.uids["related"] = f.imap.DeliverAt("INBOX", relatedMsg, day.Add(72*time.Hour))
	f.uids["reply"] = f.imap.DeliverAt("Sent", replyMsg, day.Add(2*time.Hour))
	f.imap.SetFlags("INBOX", f.uids["plain"], imap.FlagSeen, "$Work")

	f.index = filepath.Join(t.TempDir(), "index.db")
	st, err := store.Open(f.index, store.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if f.idx, err = st.Account(context.Background(), "personal"); err != nil {
		t.Fatal(err)
	}
	reader, err := imapread.New(imapread.Options{
		Account: "personal", Addr: f.imap.Addr(), Username: imaptest.Username,
		Password: func() (string, error) { return imaptest.Password, nil }, Logger: logger, TLSConfig: f.imap.TLSConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reader.Close)
	f.reader = reader
	if f.sync, err = mailsync.New(mailsync.Options{Account: "personal", Index: f.idx, Reader: reader, Logger: logger}); err != nil {
		t.Fatal(err)
	}
	f.sweep()
	if f.password, err = f.idx.AddDevice(context.Background(), "phone"); err != nil {
		t.Fatal(err)
	}

	addresses := []string{imaptest.Username, "*@example.net"}
	if err := f.idx.SyncIdentities(context.Background(), addresses, "User"); err != nil {
		t.Fatal(err)
	}
	src := &Source{Index: f.idx, Reader: reader, Addresses: addresses,
		Stale: func() { f.stale.Add(1) }}
	if opts.sending {
		f.smtp = smtptest.New(t, smtptest.Options{Username: imaptest.Username, Password: imaptest.Password})
		sender, err := smtpsend.New(smtpsend.Options{
			Account: "personal", Addr: f.smtp.Addr, TLS: smtpsend.TLSStartTLS, Username: imaptest.Username,
			Password: func() (string, error) { return imaptest.Password, nil }, TLSConfig: f.smtp.TLSConfig(), Logger: logger,
		})
		if err != nil {
			t.Fatal(err)
		}
		src.Sender, src.Logger = sender, logger
	}
	if opts.writable {
		src.Writer = imapread.NewWriter(reader)
		src.SyncFolders = f.sync.SyncFolders
		src.ChangeFolders = f.sync.ChangeFolders
		src.Changed = func(folder string) {
			f.changedMu.Lock()
			f.changed = append(f.changed, folder)
			f.changedMu.Unlock()
		}
	}
	f.src = src
	limits := opts.limits
	if limits == (jmap.Limits{}) {
		limits = jmap.DefaultLimits
	}
	acct := &jmap.Account{
		Name: "personal", Username: imaptest.Username, Index: f.idx,
		Capabilities: AccountCapabilities(limits),
		Data:         src, ReadOnly: !opts.writable,
	}
	if f.srv, err = jmap.New(jmap.Options{PublicURL: "https://mail.example.org", Accounts: []*jmap.Account{acct}, Logger: logger, Limits: limits}); err != nil {
		t.Fatal(err)
	}
	Register(f.srv)
	f.http = httptest.NewServer(f.srv.Handler())
	t.Cleanup(f.http.Close)
	f.acct = acct.ID()
	return f
}

func (f *fixture) sweep() {
	f.t.Helper()
	if err := f.sync.Sweep(context.Background(), true); err != nil {
		f.t.Fatal(err)
	}
}

// id returns the JMAP id of a delivered message.
func (f *fixture) id(name string) string {
	f.t.Helper()
	folder := "INBOX"
	if name == "reply" {
		folder = "Sent"
	}
	_, uids, err := f.idx.Folder(context.Background(), folder)
	if err != nil {
		f.t.Fatal(err)
	}
	return uids[f.uids[name]].ID
}

// mailbox returns the JMAP id of a folder.
func (f *fixture) mailbox(name string) string {
	f.t.Helper()
	box, _, err := f.idx.Folder(context.Background(), name)
	if err != nil || box == nil {
		f.t.Fatalf("no mailbox %s: %v", name, err)
	}
	return box.ID
}

// call makes one method call and returns its response's name and
// arguments.
func (f *fixture) call(name string, args map[string]any) (string, map[string]any) {
	f.t.Helper()
	if _, ok := args["accountId"]; !ok {
		args["accountId"] = f.acct
	}
	r := f.request([]any{[]any{name, args, "c"}})
	return r[0][0].(string), r[0][1].(map[string]any)
}

// request sends method calls and returns the responses.
func (f *fixture) request(calls []any) [][]any {
	f.t.Helper()
	return f.requestUsing([]string{jmap.CapCore, jmap.CapMail, CapSubmission}, calls)
}

// requestUsing sends method calls with the given capabilities.
func (f *fixture) requestUsing(using []string, calls []any) [][]any {
	f.t.Helper()
	body, _ := json.Marshal(map[string]any{
		"using":       using,
		"methodCalls": calls,
	})
	req, _ := http.NewRequest("POST", f.http.URL+"/jmap/api", bytes.NewReader(body))
	req.SetBasicAuth(imaptest.Username, f.password)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		f.t.Fatalf("status %d: %s", res.StatusCode, data)
	}
	var out struct {
		MethodResponses [][]any `json:"methodResponses"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		f.t.Fatal(err)
	}
	return out.MethodResponses
}

// get fetches one message with the given arguments.
func (f *fixture) get(id string, args map[string]any) map[string]any {
	f.t.Helper()
	args["ids"] = []string{id}
	name, out := f.call("Email/get", args)
	if name != "Email/get" {
		f.t.Fatalf("Email/get answered %s: %v", name, out)
	}
	list := out["list"].([]any)
	if len(list) != 1 {
		f.t.Fatalf("Email/get found %d: %v", len(list), out)
	}
	return list[0].(map[string]any)
}

// download fetches a blob and returns the status, headers and body.
func (f *fixture) download(account, blob, name, typ string) (int, http.Header, []byte) {
	f.t.Helper()
	u := f.http.URL + "/jmap/download/" + account + "/" + blob + "/" + name
	if typ != "" {
		u += "?type=" + typ
	}
	req, _ := http.NewRequest("GET", u, nil)
	req.SetBasicAuth(imaptest.Username, f.password)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, data
}

// waitFor waits until cond holds, and fails the test if it never does.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func asJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func errorType(name string, out map[string]any) string {
	if name != "error" {
		return ""
	}
	s, _ := out["type"].(string)
	return s
}
