package jmapmail

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
	"github.com/gureetk/kittiwake/internal/jmap"
)

const draftMsg = "From: User <user@example.org>\r\n" +
	"To: Alice Example <alice@example.org>\r\n" +
	"Subject: A draft\r\n" +
	"Message-ID: <draft-1@example.org>\r\n" +
	"In-Reply-To: <plain@example.org>\r\n" +
	"References: <plain@example.org>\r\n" +
	"Date: Fri, 6 Nov 2026 12:00:00 +0000\r\n" +
	"\r\n" +
	"Not finished yet.\r\n"

// upload posts a blob and returns the status and the answer.
func (f *fixture) upload(typ string, data []byte) (int, map[string]any) {
	f.t.Helper()
	req, _ := http.NewRequest("POST", f.http.URL+"/jmap/upload/"+f.acct+"/", bytes.NewReader(data))
	req.SetBasicAuth(imaptest.Username, f.password)
	if typ != "" {
		req.Header.Set("Content-Type", typ)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var out map[string]any
	json.Unmarshal(body, &out)
	return res.StatusCode, out
}

func (f *fixture) blob(data string) string {
	f.t.Helper()
	status, out := f.upload("message/rfc822", []byte(data))
	if status != http.StatusCreated {
		f.t.Fatalf("upload: %d %v", status, out)
	}
	return out["blobId"].(string)
}

func TestUpload(t *testing.T) {
	f := newFixtureWith(t, fixtureOptions{writable: true, limits: func() jmap.Limits {
		l := jmap.DefaultLimits
		l.MaxSizeUpload = 1000
		return l
	}()})
	status, out := f.upload("Text/Plain; Charset=UTF-8", []byte("hello"))
	if status != http.StatusCreated || out["accountId"] != f.acct || out["size"] != float64(5) ||
		out["type"] != "text/plain; charset=UTF-8" || !strings.HasPrefix(out["blobId"].(string), "u") {
		t.Errorf("upload: %d %v", status, out)
	}
	// Only the type, subtype and charset of the type given are kept.
	for given, kept := range map[string]string{
		`text/plain; name="holiday plans.txt"; charset=us-ascii; format=flowed`: "text/plain; charset=us-ascii",
		`application/pdf; name="report.pdf"`:                                    "application/pdf",
		"text/plain; charset=" + strings.Repeat("x", 41):                        "text/plain",
		"application/" + strings.Repeat("x", 128):                               "application/octet-stream",
		"not a type": "application/octet-stream",
	} {
		status, out := f.upload(given, []byte("hello"))
		if status != http.StatusCreated || out["type"] != kept {
			t.Errorf("%q: %d %v, want %q", given, status, out["type"], kept)
			continue
		}
		if u, err := f.idx.Upload(context.Background(), out["blobId"].(string)); err != nil || u.Type != kept {
			t.Errorf("%q kept as %+v, %v", given, u, err)
		}
	}
	if status, _ := f.upload("", make([]byte, 1001)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("past the limit: %d", status)
	}

	ro := newFixture(t)
	if status, _ := ro.upload("text/plain", []byte("x")); status != http.StatusForbidden {
		t.Errorf("to a read-only account: %d", status)
	}
}

func TestEmailImport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caps   []imap.Cap
		silent bool // the server does not say the new message's UID
	}{
		{"with UIDPLUS", []imap.Cap{imap.CapUIDPlus}, false},
		{"without, saying nothing", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWritableFixture(t, tc.caps...)
			f.imap.HideCopyUIDs(tc.silent)
			garden := f.mailbox("Projects/Garden")
			before := f.emailState()
			blob := f.blob(draftMsg)
			_, out := f.call("Email/import", map[string]any{"ifInState": before, "emails": map[string]any{"k1": map[string]any{
				"blobId": blob, "mailboxIds": map[string]bool{garden: true},
				"keywords": map[string]bool{"$draft": true, "$Seen": true}, "receivedAt": "2026-11-06T12:30:00Z",
			}}})
			all, _ := out["created"].(map[string]any)
			created, _ := all["k1"].(map[string]any)
			if created == nil || out["oldState"] != before || out["newState"] == before {
				t.Fatalf("Email/import: %v", out)
			}
			id := created["id"].(string)
			if created["blobId"] != "M"+id || created["size"] != float64(len(draftMsg)) {
				t.Errorf("created %v", created)
			}
			got := f.get(id, map[string]any{"properties": []string{"mailboxIds", "keywords", "receivedAt", "subject", "threadId"}})
			plainThread := f.get(f.id("plain"), map[string]any{"properties": []string{"threadId"}})["threadId"]
			if asJSON(got["mailboxIds"]) != `{"`+garden+`":true}` || asJSON(got["keywords"]) != `{"$draft":true,"$seen":true}` ||
				got["receivedAt"] != "2026-11-06T12:30:00Z" || got["subject"] != "A draft" ||
				got["threadId"] != created["threadId"] || got["threadId"] != plainThread {
				t.Errorf("the imported message: %v", got)
			}
			uids := f.serverFlagsUIDs("Projects/Garden")
			if len(uids) != 1 || !slices.Equal(f.serverFlags("Projects/Garden", uids[0]), []string{`\Draft`, `\Seen`}) {
				t.Errorf("on the server: %v", uids)
			}
			_, changes := f.call("Email/changes", map[string]any{"sinceState": before})
			if asJSON(changes["created"]) != `["`+id+`"]` {
				t.Errorf("Email/changes: %v", changes)
			}
			state := f.emailState()
			f.sweep()
			if f.emailState() != state {
				t.Error("the sync after importing changed the state")
			}
		})
	}
}

// The creation id of an imported message stands for its id later in the
// request.
func TestEmailImportCreationID(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	blob := f.blob(draftMsg)
	r := f.request([]any{
		[]any{"Email/import", map[string]any{"accountId": f.acct, "emails": map[string]any{"k1": map[string]any{
			"blobId": blob, "mailboxIds": map[string]bool{f.mailbox("INBOX"): true}}}}, "c1"},
		[]any{"Email/set", map[string]any{"accountId": f.acct, "update": map[string]any{"#k1": map[string]any{"keywords/$flagged": true}}}, "c2"},
	})
	id := r[0][1].(map[string]any)["created"].(map[string]any)["k1"].(map[string]any)["id"].(string)
	if asJSON(r[1][1].(map[string]any)["updated"]) != `{"#k1":null}` {
		t.Fatalf("Email/set: %v", r[1])
	}
	if got := f.get(id, map[string]any{"properties": []string{"keywords"}}); asJSON(got["keywords"]) != `{"$flagged":true}` {
		t.Errorf("keywords %v", got)
	}
}

func TestEmailImportRefuses(t *testing.T) {
	f := newWritableFixture(t)
	inbox, sent := f.mailbox("INBOX"), f.mailbox("Sent")
	blob := f.blob(draftMsg)
	notMail := f.blob("no header at all")
	before := f.emailState()
	for _, tc := range []struct {
		name  string
		email map[string]any
		typ   string
	}{
		{"an unknown blob", map[string]any{"blobId": "unothere", "mailboxIds": map[string]bool{inbox: true}}, "blobNotFound"},
		{"not a message", map[string]any{"blobId": notMail, "mailboxIds": map[string]bool{inbox: true}}, "invalidEmail"},
		{"two mailboxes", map[string]any{"blobId": blob, "mailboxIds": map[string]bool{inbox: true, sent: true}}, "invalidProperties"},
		{"no mailbox", map[string]any{"blobId": blob, "mailboxIds": map[string]bool{}}, "invalidProperties"},
		{"an unknown mailbox", map[string]any{"blobId": blob, "mailboxIds": map[string]bool{"mnothere": true}}, "invalidProperties"},
		{"a bad keyword", map[string]any{"blobId": blob, "mailboxIds": map[string]bool{inbox: true}, "keywords": map[string]bool{"a b": true}}, "invalidProperties"},
		{"a bad date", map[string]any{"blobId": blob, "mailboxIds": map[string]bool{inbox: true}, "receivedAt": "yesterday"}, "invalidProperties"},
	} {
		_, out := f.call("Email/import", map[string]any{"emails": map[string]any{"k1": tc.email}})
		if e := setErr(out, "notCreated", "k1"); e["type"] != tc.typ {
			t.Errorf("%s: %v", tc.name, out)
		}
	}
	if f.emailState() != before || slices.Contains(f.imap.Commands(), "APPEND") {
		t.Error("a refused import changed something")
	}
	if name, out := f.call("Email/import", map[string]any{"ifInState": "nonsense", "emails": map[string]any{}}); errorType(name, out) != "stateMismatch" {
		t.Errorf("a wrong ifInState: %s %v", name, out)
	}
	ro := newFixture(t)
	if name, out := ro.call("Email/import", map[string]any{"emails": map[string]any{}}); errorType(name, out) != "accountReadOnly" {
		t.Errorf("a read-only account: %s %v", name, out)
	}
}

// A message without a Message-ID, added where the server does not say its
// UID, cannot be found again at once. It is reported as failed, and shows
// up as a new message.
func TestEmailImportLost(t *testing.T) {
	f := newWritableFixture(t)
	f.imap.HideCopyUIDs(true)
	blob := f.blob("From: someone@example.org\r\nSubject: no id\r\n\r\nhi\r\n")
	_, out := f.call("Email/import", map[string]any{"emails": map[string]any{"k1": map[string]any{
		"blobId": blob, "mailboxIds": map[string]bool{f.mailbox("INBOX"): true}}}})
	if setErr(out, "notCreated", "k1")["type"] != "serverFail" {
		t.Errorf("Email/import: %v", out)
	}
	_, list := f.call("Email/query", map[string]any{"filter": map[string]any{"inMailbox": f.mailbox("INBOX")}})
	if n := len(list["ids"].([]any)); n != 5 {
		t.Errorf("the inbox holds %d messages; the one added should be among them", n)
	}
}

// The UID the server gave a message it took counts only under the
// UIDVALIDITY it gave with it: a folder renumbered meanwhile has another
// message under that UID.
func TestEmailImportIntoAFolderRenumberedMeanwhile(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	garden := f.mailbox("Projects/Garden")
	sync := f.src.SyncFolders
	f.src.SyncFolders = func(ctx context.Context, folders ...string) error {
		f.imap.ReplaceFolder("Projects/Garden")
		f.imap.DeliverMessage("Projects/Garden", "From: someone@example.org\r\nSubject: Another\r\nMessage-ID: <another@example.org>\r\n\r\nhi\r\n")
		f.imap.DeliverMessage("Projects/Garden", draftMsg)
		return sync(ctx, folders...)
	}
	_, out := f.call("Email/import", map[string]any{"emails": map[string]any{"k1": map[string]any{
		"blobId": f.blob(draftMsg), "mailboxIds": map[string]bool{garden: true}}}})
	all, _ := out["created"].(map[string]any)
	created, _ := all["k1"].(map[string]any)
	if created == nil {
		t.Fatalf("Email/import: %v", out)
	}
	if got := f.get(created["id"].(string), map[string]any{"properties": []string{"subject"}}); got["subject"] != "A draft" {
		t.Errorf("the id given for the imported message is that of %v", got)
	}
}
