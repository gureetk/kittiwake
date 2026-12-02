package jmapmail

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/imaptest"
	"github.com/gureetk/kittiwake/internal/smtpsend"
	"github.com/gureetk/kittiwake/internal/smtptest"
)

func newSendingFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, fixtureOptions{writable: true, sending: true})
}

// drafts makes a Drafts folder and returns its id.
func (f *fixture) drafts() string {
	f.t.Helper()
	_, out := f.call("Mailbox/set", map[string]any{"create": map[string]any{"d": map[string]any{"name": "Drafts"}}})
	created, _ := out["created"].(map[string]any)
	d, _ := created["d"].(map[string]any)
	if d == nil {
		f.t.Fatalf("no Drafts: %v", out)
	}
	return d["id"].(string)
}

// identity returns the id of the identity with the given address.
func (f *fixture) identity(email string) string {
	f.t.Helper()
	id := f.identities()[email]
	if id == nil {
		f.t.Fatalf("no identity %s", email)
	}
	return id["id"].(string)
}

// draft returns the properties of a message to create in mailbox.
func draft(mailbox, from string, to ...string) map[string]any {
	rcpt := []map[string]string{}
	for _, t := range to {
		rcpt = append(rcpt, map[string]string{"email": t})
	}
	return map[string]any{
		"mailboxIds": map[string]bool{mailbox: true},
		"keywords":   map[string]bool{"$draft": true, "$seen": true},
		"from":       []map[string]string{{"name": "User", "email": from}},
		"to":         rcpt,
		"subject":    "Hello",
		"textBody":   []map[string]any{{"partId": "t", "type": "text/plain"}},
		"bodyValues": map[string]any{"t": map[string]any{"value": "Hi.\n"}},
	}
}

// submit makes one EmailSubmission and returns the error it was refused
// with, or nil.
func (f *fixture) submit(sub map[string]any) map[string]any {
	f.t.Helper()
	_, out := f.call("EmailSubmission/set", map[string]any{"create": map[string]any{"s": sub}})
	if nc, _ := out["notCreated"].(map[string]any); nc != nil {
		return nc["s"].(map[string]any)
	}
	if c, _ := out["created"].(map[string]any); c == nil || c["s"] == nil {
		f.t.Fatalf("EmailSubmission/set: %v", out)
	}
	return nil
}

// The way a JMAP app sends: save the draft and submit it in one request,
// and have the server move it to Sent once it has gone.
func TestSendADraft(t *testing.T) {
	f := newSendingFixture(t)
	drafts, sent := f.drafts(), f.mailbox("Sent")
	me := f.identity("user@example.org")
	_, out := f.call("EmailSubmission/get", map[string]any{"ids": nil})
	start := out["state"].(string)

	message := draft(drafts, "user@example.org", "friend@example.net")
	message["cc"] = []map[string]string{{"email": "copy@example.net"}, {"email": "FRIEND@example.net"}}
	message["bcc"] = []map[string]string{{"name": "Hidden", "email": "hidden@example.net"}}
	r := f.request([]any{
		[]any{"Email/set", map[string]any{"accountId": f.acct, "create": map[string]any{"draft": message}}, "0"},
		[]any{"EmailSubmission/set", map[string]any{"accountId": f.acct,
			"create": map[string]any{"send": map[string]any{"identityId": me, "emailId": "#draft"}},
			"onSuccessUpdateEmail": map[string]any{"#send": map[string]any{
				"mailboxIds/" + drafts: nil, "mailboxIds/" + sent: true, "keywords/$draft": nil,
			}},
		}, "1"},
	})
	if len(r) != 3 || r[0][0] != "Email/set" || r[1][0] != "EmailSubmission/set" || r[2][0] != "Email/set" || r[2][2] != "1" {
		t.Fatalf("responses %v", r)
	}
	email := r[0][1].(map[string]any)["created"].(map[string]any)["draft"].(map[string]any)["id"].(string)
	set := r[1][1].(map[string]any)
	created := set["created"].(map[string]any)["send"].(map[string]any)
	id := created["id"].(string)
	if created["undoStatus"] != "final" || created["threadId"] == "" || created["sendAt"] == nil || set["oldState"] != start {
		t.Errorf("created %v", set)
	}
	if up := r[2][1].(map[string]any)["updated"].(map[string]any); !hasKey(up, email) {
		t.Errorf("the implicit Email/set: %v", r[2][1])
	}

	msgs := f.smtp.Messages()
	if len(msgs) != 1 {
		t.Fatalf("%d messages sent", len(msgs))
	}
	m := msgs[0]
	if m.From != "user@example.org" || !slices.Equal(m.To, []string{"friend@example.net", "copy@example.net", "hidden@example.net"}) {
		t.Errorf("envelope %q %q", m.From, m.To)
	}
	if _, ok := smtptest.Header(m.Data, "Bcc"); ok || strings.Contains(string(m.Data), "hidden@") {
		t.Errorf("the Bcc field was sent:\n%s", m.Data)
	}
	if subject, _ := smtptest.Header(m.Data, "Subject"); subject != "Hello" || !strings.Contains(string(m.Data), "Hi.") {
		t.Errorf("message:\n%s", m.Data)
	}

	// Filed in Sent, no longer a draft; the copy in the mailbox keeps its
	// Bcc field, which is the sender's record of it.
	got := f.get(email, map[string]any{"properties": []string{"mailboxIds", "keywords", "bcc"}})
	if asJSON(got["mailboxIds"]) != `{"`+sent+`":true}` || asJSON(got["keywords"]) != `{"$seen":true}` || got["bcc"] == nil {
		t.Errorf("the message after sending: %v", got)
	}

	_, out = f.call("EmailSubmission/get", map[string]any{"ids": []string{id}})
	sub := out["list"].([]any)[0].(map[string]any)
	if sub["identityId"] != me || sub["emailId"] != email || sub["undoStatus"] != "final" ||
		asJSON(sub["envelope"]) != `{"mailFrom":{"email":"user@example.org","parameters":null},"rcptTo":[{"email":"friend@example.net","parameters":null},{"email":"copy@example.net","parameters":null},{"email":"hidden@example.net","parameters":null}]}` ||
		asJSON(sub["dsnBlobIds"]) != `[]` {
		t.Errorf("submission %s", asJSON(sub))
	}
	status := sub["deliveryStatus"].(map[string]any)
	if len(status) != 3 || asJSON(status["friend@example.net"]) != `{"delivered":"queued","displayed":"unknown","smtpReply":"250 2.0.0 Ok: queued as Q1"}` {
		t.Errorf("delivery %s", asJSON(status))
	}

	_, out = f.call("EmailSubmission/changes", map[string]any{"sinceState": start})
	if asJSON(out["created"]) != `["`+id+`"]` {
		t.Errorf("changes %v", out)
	}
	for filter, want := range map[string]string{
		`{"emailIds":["` + email + `"]}`:                                   `["` + id + `"]`,
		`{"identityIds":["nope"]}`:                                         `[]`,
		`{"undoStatus":"pending"}`:                                         `[]`,
		`{"operator":"NOT","conditions":[{"undoStatus":"pending"}]}`:       `["` + id + `"]`,
		`{"after":"2000-01-01T00:00:00Z","before":"2100-01-01T00:00:00Z"}`: `["` + id + `"]`,
	} {
		var parsed any
		if err := jsonUnmarshal(filter, &parsed); err != nil {
			t.Fatal(err)
		}
		_, out = f.call("EmailSubmission/query", map[string]any{"filter": parsed, "sort": []map[string]any{{"property": "sentAt", "isAscending": false}}})
		if asJSON(out["ids"]) != want {
			t.Errorf("query %s: %v", filter, out)
		}
	}
	name, out := f.call("EmailSubmission/query", map[string]any{"sort": []map[string]any{{"property": "size"}}})
	if name != "error" || out["type"] != "unsupportedSort" {
		t.Errorf("sorting by size: %s %v", name, out)
	}
	name, out = f.call("EmailSubmission/queryChanges", map[string]any{"sinceQueryState": start})
	if name != "error" || out["type"] != "cannotCalculateChanges" {
		t.Errorf("queryChanges: %s %v", name, out)
	}

	_, out = f.call("EmailSubmission/set", map[string]any{"update": map[string]any{
		id: map[string]any{"undoStatus": "canceled"},
	}})
	if e := out["notUpdated"].(map[string]any)[id].(map[string]any); e["type"] != "cannotUnsend" {
		t.Errorf("cancelling: %v", e)
	}
	_, out = f.call("EmailSubmission/set", map[string]any{"update": map[string]any{
		id: map[string]any{"undoStatus": "final"},
	}})
	if asJSON(out["updated"]) != `{"`+id+`":null}` {
		t.Errorf("setting what it is: %v", out)
	}
	_, out = f.call("EmailSubmission/set", map[string]any{"update": map[string]any{
		id: map[string]any{"emailId": "e-other"},
	}})
	if e := out["notUpdated"].(map[string]any)[id].(map[string]any); e["type"] != "invalidProperties" {
		t.Errorf("changing the message: %v", e)
	}
	_, out = f.call("EmailSubmission/set", map[string]any{"destroy": []string{id, "s-nope"}})
	if asJSON(out["destroyed"]) != `["`+id+`"]` || out["notDestroyed"].(map[string]any)["s-nope"] == nil {
		t.Errorf("destroy %v", out)
	}
	if _, out = f.call("EmailSubmission/get", map[string]any{"ids": []string{id}}); asJSON(out["notFound"]) != `["`+id+`"]` {
		t.Errorf("after destroying: %v", out)
	}
	// Forgetting the submission leaves the message.
	f.get(email, map[string]any{"properties": []string{"id"}})

	for _, private := range []string{"friend@", "copy@", "hidden@", "Hello"} {
		if strings.Contains(f.logs.String(), private) {
			t.Errorf("the log holds %q", private)
		}
	}
	if !strings.Contains(f.logs.String(), `msg="message sent"`) {
		t.Error("sending was not logged")
	}
}

func TestSendAndDestroyTheMessage(t *testing.T) {
	f := newSendingFixture(t)
	drafts := f.drafts()
	email := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)
	r := f.request([]any{
		[]any{"EmailSubmission/set", map[string]any{"accountId": f.acct,
			"create":                map[string]any{"send": map[string]any{"identityId": f.identity("user@example.org"), "emailId": email}},
			"onSuccessDestroyEmail": []string{"#send", "#never"},
		}, "1"},
	})
	if len(r) != 2 || r[1][0] != "Email/set" || asJSON(r[1][1].(map[string]any)["destroyed"]) != `["`+email+`"]` {
		t.Fatalf("responses %v", r)
	}
	if len(f.smtp.Messages()) != 1 {
		t.Error("not sent")
	}
}

// sendAndFile is how an app sends a draft: submit it, and have it moved to
// Sent once it has gone.
func (f *fixture) sendAndFile(email, drafts, sent string) []any {
	return []any{"EmailSubmission/set", map[string]any{"accountId": f.acct,
		"create": map[string]any{"send": map[string]any{"identityId": f.identity("user@example.org"), "emailId": email}},
		"onSuccessUpdateEmail": map[string]any{"#send": map[string]any{
			"mailboxIds/" + drafts: nil, "mailboxIds/" + sent: true, "keywords/$draft": nil,
		}},
	}, "1"}
}

// filed reports whether a message is in the given mailbox and no draft.
func (f *fixture) filed(email, mailbox string) bool {
	got := f.get(email, map[string]any{"properties": []string{"mailboxIds", "keywords"}})
	return asJSON(got["mailboxIds"]) == `{"`+mailbox+`":true}` && asJSON(got["keywords"]) == `{"$seen":true}`
}

// A phone can lose its connection while its message is on the way to the
// mail server. The message is sent all the same, and so that the app does
// not send it again when it comes back, the rest is done too: the
// submission is on record and the draft is filed.
func TestSendingOutlivesTheClient(t *testing.T) {
	f := newSendingFixture(t)
	drafts, sent := f.drafts(), f.mailbox("Sent")
	email := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)
	release := f.smtp.HoldData()
	defer release()

	body, _ := json.Marshal(map[string]any{
		"using":       []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", CapSubmission},
		"methodCalls": []any{f.sendAndFile(email, drafts, sent)},
	})
	ctx, hangUp := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", f.http.URL+"/jmap/api", bytes.NewReader(body))
	req.SetBasicAuth(imaptest.Username, f.password)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	waitFor(t, "the message to be on its way", func() bool { return slices.Contains(f.smtp.Commands(), "DATA") })
	hangUp()
	<-gone
	release()

	waitFor(t, "the message to be sent", func() bool { return len(f.smtp.Messages()) == 1 })
	waitFor(t, "the submission to be on record", func() bool {
		_, out := f.call("EmailSubmission/get", map[string]any{"ids": nil})
		return len(out["list"].([]any)) == 1
	})
	waitFor(t, "the draft to be filed", func() bool { return f.filed(email, sent) })
	if n := len(f.smtp.Messages()); n != 1 {
		t.Errorf("%d messages sent, want 1", n)
	}
}

// The program can be told to stop while a message is on its way. Stopping
// waits for it: the submission is on record and the draft filed before
// the index closes, and nothing more is sent after that.
func TestStoppingWaitsForAMessageBeingSent(t *testing.T) {
	f := newSendingFixture(t)
	drafts, sent := f.drafts(), f.mailbox("Sent")
	email := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)
	second := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)
	identity := f.identity("user@example.org")
	release := f.smtp.HoldData()
	defer release()

	answered := make(chan struct{})
	go func() {
		defer close(answered)
		f.request([]any{f.sendAndFile(email, drafts, sent)})
	}()
	waitFor(t, "the message to be on its way", func() bool { return slices.Contains(f.smtp.Commands(), "DATA") })

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		f.src.Finish()
	}()
	select {
	case <-finished:
		t.Fatal("stopping did not wait for the message being sent")
	case <-time.After(200 * time.Millisecond):
	}
	release()
	<-finished
	<-answered

	// No waiting for these: they were done before Finish returned.
	if _, out := f.call("EmailSubmission/get", map[string]any{"ids": nil}); len(out["list"].([]any)) != 1 {
		t.Errorf("submissions on record: %v", out["list"])
	}
	if !f.filed(email, sent) {
		t.Error("the draft was not filed")
	}
	name, out := f.call("EmailSubmission/set", map[string]any{"create": map[string]any{"s": map[string]any{"identityId": identity, "emailId": second}}})
	if errorType(name, out) != "serverUnavailable" || len(f.smtp.Messages()) != 1 {
		t.Errorf("a send after stopping: %s %v, %d sent", name, out, len(f.smtp.Messages()))
	}
}

// Two calls made at once to send the same draft, each naming the state it
// expects, do not both send it: they take turns, and the second finds the
// state moved on.
func TestSendsOfOneAccountTakeTurns(t *testing.T) {
	f := newSendingFixture(t)
	email := f.create(draft(f.drafts(), "user@example.org", "friend@example.net"))["id"].(string)
	identity := f.identity("user@example.org")
	_, got := f.call("EmailSubmission/get", map[string]any{"ids": []string{}})
	state := got["state"].(string)
	release := f.smtp.HoldData()
	defer release()

	results := make(chan string, 2)
	send := func() {
		r := f.request([]any{[]any{"EmailSubmission/set", map[string]any{"accountId": f.acct, "ifInState": state,
			"create": map[string]any{"s": map[string]any{"identityId": identity, "emailId": email}}}, "c"}})
		name, out := r[0][0].(string), r[0][1].(map[string]any)
		if name == "error" {
			results <- out["type"].(string)
			return
		}
		results <- name
	}
	go send()
	waitFor(t, "the message to be on its way", func() bool { return slices.Contains(f.smtp.Commands(), "DATA") })
	go send()
	// The second call has nothing to wait for but the first.
	time.Sleep(200 * time.Millisecond)
	release()
	a, b := <-results, <-results
	if got := []string{a, b}; !slices.Contains(got, "EmailSubmission/set") || !slices.Contains(got, "stateMismatch") {
		t.Errorf("the two calls answered %q", got)
	}
	if n := len(f.smtp.Messages()); n != 1 {
		t.Errorf("%d messages sent, want 1", n)
	}
}

// Once a message has gone, the call that sent it reports it as sent
// whatever goes wrong afterwards, and does what was asked to be done with
// the message. A client told that the call failed would send it again.
func TestSentIsReportedThoughTheRecordFails(t *testing.T) {
	f := newSendingFixture(t)
	drafts, sent := f.drafts(), f.mailbox("Sent")
	email := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)

	// The index refuses to keep any submission.
	db, err := sql.Open("sqlite3", "file:"+f.index)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER no_submissions BEFORE INSERT ON submissions BEGIN SELECT RAISE(ABORT, 'refused for the test'); END`); err != nil {
		t.Fatal(err)
	}

	r := f.request([]any{f.sendAndFile(email, drafts, sent)})
	if len(r) != 2 || r[0][0] != "EmailSubmission/set" || r[1][0] != "Email/set" {
		t.Fatalf("responses %v", r)
	}
	created, _ := r[0][1].(map[string]any)["created"].(map[string]any)["send"].(map[string]any)
	if created == nil || created["id"] == "" || created["undoStatus"] != "final" {
		t.Errorf("a message that was sent is not reported as sent: %v", r[0][1])
	}
	if n := len(f.smtp.Messages()); n != 1 {
		t.Errorf("%d messages sent, want 1", n)
	}
	if !f.filed(email, sent) {
		t.Error("the draft was not filed")
	}
	if !strings.Contains(f.logs.String(), "the index could not record it") {
		t.Errorf("the missing record is not in the log:\n%s", f.logs)
	}
}

// failingSender sends its first message and fails on the next in a way
// that is nobody's answer about that message.
type failingSender struct {
	Sender
	sent int
}

func (s *failingSender) Send(ctx context.Context, env smtpsend.Envelope, msg []byte) (*smtpsend.Sent, error) {
	if s.sent++; s.sent > 1 {
		return nil, errors.New("something broke")
	}
	return s.Sender.Send(ctx, env, msg)
}

// A call that sends two messages and fails on the second still reports the
// first as sent.
func TestAFailureAfterASendDoesNotFailTheCall(t *testing.T) {
	f := newSendingFixture(t)
	drafts := f.drafts()
	me := f.identity("user@example.org")
	first := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)
	second := f.create(draft(drafts, "user@example.org", "other@example.net"))["id"].(string)
	f.src.Sender = &failingSender{Sender: f.src.Sender}

	name, out := f.call("EmailSubmission/set", map[string]any{"create": map[string]any{
		"a": map[string]any{"identityId": me, "emailId": first},
		"b": map[string]any{"identityId": me, "emailId": second},
	}})
	if name != "EmailSubmission/set" {
		t.Fatalf("the call failed although a message was sent: %s %v", name, out)
	}
	if c, _ := out["created"].(map[string]any); c == nil || c["a"] == nil || c["b"] != nil {
		t.Errorf("created %v", out["created"])
	}
	if e := setErr(out, "notCreated", "b"); e["type"] != "forbiddenToSend" {
		t.Errorf("the message that was not sent: %v", out["notCreated"])
	}
	if n := len(f.smtp.Messages()); n != 1 {
		t.Errorf("%d messages sent, want 1", n)
	}

	// With nothing sent, the same failure fails the call, as before.
	name, out = f.call("EmailSubmission/set", map[string]any{"create": map[string]any{
		"b": map[string]any{"identityId": me, "emailId": second},
	}})
	if errorType(name, out) != "serverUnavailable" {
		t.Errorf("a failure with nothing sent: %s %v", name, out)
	}
}

// A submission made in a call can be named later in the same call by its
// creation id.
func TestSubmissionNamedInTheSameCall(t *testing.T) {
	f := newSendingFixture(t)
	email := f.create(draft(f.drafts(), "user@example.org", "friend@example.net"))["id"].(string)
	_, out := f.call("EmailSubmission/set", map[string]any{
		"create":  map[string]any{"a": map[string]any{"identityId": f.identity("user@example.org"), "emailId": email}},
		"update":  map[string]any{"#a": map[string]any{"undoStatus": "final"}},
		"destroy": []string{"#a"},
	})
	id := createdID(t, out, "a")
	if asJSON(out["updated"]) != `{"#a":null}` || asJSON(out["destroyed"]) != `["`+id+`"]` {
		t.Errorf("EmailSubmission/set: %v", out)
	}
}

// Neither kind of blind copy is named in what is sent.
func TestBlindCopiesAreNotNamed(t *testing.T) {
	f := newSendingFixture(t)
	blob := f.blob("From: User <user@example.org>\r\nTo: friend@example.net\r\nBcc: hidden@example.net\r\n" +
		"Resent-Bcc: other@example.net\r\nSubject: Hello\r\nMessage-ID: <blind@example.org>\r\n\r\nHi.\r\n")
	_, out := f.call("Email/import", map[string]any{"emails": map[string]any{"k1": map[string]any{
		"blobId": blob, "mailboxIds": map[string]bool{f.drafts(): true}}}})
	email := createdID(t, out, "k1")
	if e := f.submit(map[string]any{"identityId": f.identity("user@example.org"), "emailId": email}); e != nil {
		t.Fatal(e)
	}
	data := string(f.smtp.Messages()[0].Data)
	if strings.Contains(data, "hidden@") || strings.Contains(data, "other@") || !strings.Contains(data, "Subject: Hello") {
		t.Errorf("sent:\n%s", data)
	}
}

// A message put into the mailbox by another program may end a line with a
// carriage return alone. What is sent has every line ending made whole, so
// a field behind such a line ending is a field, and is read as one before
// that: taken out if it names blind copies, and checked if it says who the
// message is from.
func TestAFieldBehindALoneCarriageReturnIsRead(t *testing.T) {
	f := newSendingFixture(t)
	identity := f.identity("user@example.org")
	send := func(text string) map[string]any {
		uid := f.imap.DeliverMessage("INBOX", text)
		f.sweep()
		_, uids, err := f.idx.Folder(context.Background(), "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		return f.submit(map[string]any{"identityId": identity, "emailId": uids[uid].ID})
	}

	if e := send("From: User <user@example.org>\r\nTo: friend@example.net\r\nSubject: Hi\rBcc: hidden@example.net\r\n\r\nHi.\r\n"); e != nil {
		t.Fatal(e)
	}
	sent := f.smtp.Messages()[0]
	if strings.Contains(string(sent.Data), "hidden@") || !slices.Contains(sent.To, "hidden@example.net") {
		t.Errorf("sent to %q:\n%q", sent.To, sent.Data)
	}

	e := send("Subject: Hi\rFrom: Other <other@example.com>\r\nFrom: User <user@example.org>\r\nTo: friend@example.net\r\n\r\nHi.\r\n")
	if e == nil || e["type"] != "invalidEmail" || len(f.smtp.Messages()) != 1 {
		t.Errorf("two From fields, one behind a carriage return: %v, %d sent", e, len(f.smtp.Messages()))
	}
}

// Who a message is from is read by the rules, with no allowance: a field
// that breaks them may show its reader an address that a forgiving reading
// passed over.
func TestTheSenderIsReadStrictly(t *testing.T) {
	f := newSendingFixture(t)
	identity := f.identity("user@example.org")
	for _, from := range []string{
		"other@example.com (x <user@example.org>",
		"Other <other@example.com> \"User <user@example.org>",
		"other@example.com; <user@example.org>",
		"<user@example.org",
	} {
		uid := f.imap.DeliverMessage("INBOX", "From: "+from+"\r\nTo: friend@example.net\r\nSubject: Hi\r\n\r\nHi.\r\n")
		f.sweep()
		_, uids, err := f.idx.Folder(context.Background(), "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		e := f.submit(map[string]any{"identityId": identity, "emailId": uids[uid].ID})
		if e == nil || e["type"] != "invalidEmail" {
			t.Errorf("From: %s: %v", from, e)
		}
	}
	if n := len(f.smtp.Messages()); n != 0 {
		t.Errorf("%d sent", n)
	}

	// A name in another alphabet, and a list of two the identity allows,
	// are within the rules.
	uid := f.imap.DeliverMessage("INBOX", "From: =?utf-8?q?Us=C3=A9r?= <user@example.org>,\r\n User <user@example.org>\r\nSender: user@example.org\r\n"+
		"To: friend@example.net\r\nSubject: Hi\r\n\r\nHi.\r\n")
	f.sweep()
	_, uids, err := f.idx.Folder(context.Background(), "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if e := f.submit(map[string]any{"identityId": identity, "emailId": uids[uid].ID}); e != nil {
		t.Error(e)
	}
}

// A message that has gone from the mail server cannot be sent, and that is
// an answer about the message.
func TestSendingAMessageThatIsGone(t *testing.T) {
	f := newSendingFixture(t)
	me := f.identity("user@example.org")
	id, uid := f.id("plain"), f.uids["plain"]
	f.imap.Remove("INBOX", uid)
	e := f.submit(map[string]any{"identityId": me, "emailId": id})
	if e["type"] != "invalidProperties" || asJSON(e["properties"]) != `["emailId"]` {
		t.Errorf("sending a message that has gone: %v", e)
	}
	if f.stale.Load() == 0 {
		t.Error("no sync was asked for")
	}
}

// The return address comes from the Sender field when there is one, and
// is the identity's own when that is not an address it allows.
func TestReturnAddress(t *testing.T) {
	f := newSendingFixture(t)
	drafts := f.drafts()
	me := f.identity("user@example.org")
	for sender, want := range map[string]string{
		"user@EXAMPLE.org":      "user@EXAMPLE.org",
		"assistant@example.com": "user@example.org",
		"":                      "user@example.org",
	} {
		message := draft(drafts, "user@example.org", "friend@example.net")
		if sender != "" {
			message["sender"] = []map[string]string{{"email": sender}}
		}
		email := f.create(message)["id"].(string)
		if e := f.submit(map[string]any{"identityId": me, "emailId": email}); e != nil {
			t.Fatalf("sender %q: %v", sender, e)
		}
		msgs := f.smtp.Messages()
		if got := msgs[len(msgs)-1].From; got != want {
			t.Errorf("sender %q: return address %q, want %q", sender, got, want)
		}
	}
	two := draft(drafts, "user@example.org", "friend@example.net")
	two["from"] = []map[string]string{{"email": "user@example.org"}, {"email": "user@example.org"}}
	email := f.create(two)["id"].(string)
	if e := f.submit(map[string]any{"identityId": me, "emailId": email}); e == nil || e["type"] != "invalidEmail" {
		t.Errorf("two From addresses and no Sender: %v", e)
	}
}

func TestSendFromAWildcardIdentity(t *testing.T) {
	f := newSendingFixture(t)
	drafts := f.drafts()
	email := f.create(draft(drafts, "alias@example.net", "friend@example.net"))["id"].(string)
	if e := f.submit(map[string]any{"identityId": f.identity("user@example.org"), "emailId": email}); e == nil || e["type"] != "forbiddenFrom" {
		t.Errorf("sent as alias@ with the identity for user@: %v", e)
	}
	if e := f.submit(map[string]any{"identityId": f.identity("*@example.net"), "emailId": email}); e != nil {
		t.Fatalf("refused: %v", e)
	}
	if m := f.smtp.Messages(); len(m) != 1 || m[0].From != "alias@example.net" {
		t.Errorf("sent %v", m)
	}
}

func TestSubmissionRefusals(t *testing.T) {
	f := newSendingFixture(t)
	drafts := f.drafts()
	me := f.identity("user@example.org")
	email := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)
	elsewhere := f.create(draft(drafts, "user@example.com", "friend@example.net"))["id"].(string)
	nobody := f.create(draft(drafts, "user@example.org"))["id"].(string)
	noFrom := draft(drafts, "user@example.org", "friend@example.net")
	delete(noFrom, "from")
	fromless := f.create(noFrom)["id"].(string)
	many := []map[string]any{}
	for i := range maxRecipients + 1 {
		many = append(many, map[string]any{"email": "r" + strconv.Itoa(i) + "@example.net"})
	}

	for name, tc := range map[string]struct {
		sub  map[string]any
		want string
	}{
		"no identity":          {map[string]any{"emailId": email}, "invalidProperties"},
		"an unknown identity":  {map[string]any{"identityId": "i-nope", "emailId": email}, "invalidProperties"},
		"an unknown message":   {map[string]any{"identityId": me, "emailId": "e-nope"}, "invalidProperties"},
		"an unknown creation":  {map[string]any{"identityId": me, "emailId": "#nope"}, "invalidProperties"},
		"a server-set field":   {map[string]any{"identityId": me, "emailId": email, "threadId": "t"}, "invalidProperties"},
		"pending":              {map[string]any{"identityId": me, "emailId": email, "undoStatus": "pending"}, "invalidProperties"},
		"an unknown field":     {map[string]any{"identityId": me, "emailId": email, "sendLater": true}, "invalidProperties"},
		"from another address": {map[string]any{"identityId": me, "emailId": elsewhere}, "forbiddenFrom"},
		"no From":              {map[string]any{"identityId": me, "emailId": fromless}, "invalidEmail"},
		"no recipients":        {map[string]any{"identityId": me, "emailId": nobody}, "noRecipients"},
		"a return address the configuration does not allow": {map[string]any{"identityId": me, "emailId": email, "envelope": map[string]any{
			"mailFrom": map[string]any{"email": "user@example.com"}, "rcptTo": []any{map[string]any{"email": "friend@example.net"}}}}, "forbiddenMailFrom"},
		"the null return path": {map[string]any{"identityId": me, "emailId": email, "envelope": map[string]any{
			"mailFrom": map[string]any{"email": ""}, "rcptTo": []any{map[string]any{"email": "friend@example.net"}}}}, "forbiddenMailFrom"},
		"SMTP parameters": {map[string]any{"identityId": me, "emailId": email, "envelope": map[string]any{
			"mailFrom": map[string]any{"email": "user@example.org", "parameters": map[string]any{"RET": "HDRS"}}, "rcptTo": []any{map[string]any{"email": "friend@example.net"}}}}, "invalidProperties"},
		"an envelope without recipients": {map[string]any{"identityId": me, "emailId": email, "envelope": map[string]any{
			"mailFrom": map[string]any{"email": "user@example.org"}}}, "invalidProperties"},
		"too many recipients": {map[string]any{"identityId": me, "emailId": email, "envelope": map[string]any{
			"mailFrom": map[string]any{"email": "user@example.org"}, "rcptTo": many}}, "tooManyRecipients"},
		"a recipient that is no address": {map[string]any{"identityId": me, "emailId": email, "envelope": map[string]any{
			"mailFrom": map[string]any{"email": "user@example.org"}, "rcptTo": []any{map[string]any{"email": "friend@example.net\r\nDATA"}}}}, "invalidRecipients"},
	} {
		e := f.submit(tc.sub)
		if e == nil || e["type"] != tc.want {
			t.Errorf("%s: %v, want %s", name, e, tc.want)
		}
		if tc.want == "tooManyRecipients" && e["maxRecipients"] != float64(maxRecipients) {
			t.Errorf("%s: %v", name, e)
		}
		if tc.want == "invalidRecipients" && (asJSON(e["invalidRecipients"]) != `["friend@example.net\r\nDATA"]` || !strings.Contains(e["description"].(string), "not addresses")) {
			t.Errorf("%s: %v", name, e)
		}
	}
	if n := len(f.smtp.Messages()); n != 0 {
		t.Errorf("%d messages sent", n)
	}
	for _, c := range f.smtp.Commands() {
		if strings.HasPrefix(c, "MAIL") {
			t.Errorf("the mail server heard %q", c)
		}
	}

	// An envelope the client gives decides who gets the message.
	if e := f.submit(map[string]any{"identityId": me, "emailId": email, "envelope": map[string]any{
		"mailFrom": map[string]any{"email": "user@example.org", "parameters": nil},
		"rcptTo":   []any{map[string]any{"email": "other@example.net", "parameters": map[string]any{}}}}}); e != nil {
		t.Fatalf("with an envelope: %v", e)
	}
	if m := f.smtp.Messages(); len(m) != 1 || !slices.Equal(m[0].To, []string{"other@example.net"}) {
		t.Errorf("sent %v", m)
	}
}

func TestMailServerRefusals(t *testing.T) {
	f := newSendingFixture(t)
	drafts := f.drafts()
	me := f.identity("user@example.org")
	email := f.create(draft(drafts, "user@example.org", "friend@example.net", "gone@example.net"))["id"].(string)

	f.smtp.RejectTo("gone@example.net", 550)
	r := f.request([]any{
		[]any{"EmailSubmission/set", map[string]any{"accountId": f.acct,
			"create":               map[string]any{"s": map[string]any{"identityId": me, "emailId": email}},
			"onSuccessUpdateEmail": map[string]any{"#s": map[string]any{"keywords/$draft": nil}},
		}, "1"},
	})
	if len(r) != 1 {
		t.Errorf("an Email/set after a failure: %v", r)
	}
	e := r[0][1].(map[string]any)["notCreated"].(map[string]any)["s"].(map[string]any)
	if e["type"] != "invalidRecipients" || asJSON(e["invalidRecipients"]) != `["gone@example.net"]` || !strings.Contains(e["description"].(string), "recipient rejected") {
		t.Errorf("a refused recipient: %v", e)
	}
	if got := f.get(email, map[string]any{"properties": []string{"keywords"}}); asJSON(got["keywords"]) != `{"$draft":true,"$seen":true}` {
		t.Errorf("the draft changed: %v", got)
	}
	f.smtp.RejectTo("gone@example.net", 0)

	for name, tc := range map[string]struct {
		setup func()
		want  string
		says  string
	}{
		"the sender refused":  {func() { f.smtp.RejectFrom(553) }, "forbiddenMailFrom", "not allowed"},
		"too large":           {func() { f.smtp.RejectFrom(552) }, "tooLarge", ""},
		"the message refused": {func() { f.smtp.RejectData(554) }, "forbiddenToSend", "message refused"},
		"busy":                {func() { f.smtp.RejectFrom(451) }, "forbiddenToSend", "try again later"},
		"no reply":            {func() { f.smtp.DropData(true) }, "forbiddenToSend", "may have been sent"},
	} {
		tc.setup()
		e := f.submit(map[string]any{"identityId": me, "emailId": email})
		if e == nil || e["type"] != tc.want || !strings.Contains(e["description"].(string), tc.says) {
			t.Errorf("%s: %v", name, e)
		}
		if tc.want == "tooLarge" && e["maxSize"] == nil {
			t.Errorf("%s: no maxSize: %v", name, e)
		}
		f.smtp.RejectFrom(0)
		f.smtp.RejectData(0)
		f.smtp.DropData(false)
	}
	if strings.Contains(f.logs.String(), "gone@") {
		t.Error("the log holds a refused address")
	}
}

func TestSendingNotSetUp(t *testing.T) {
	f := newWritableFixture(t)
	drafts := f.drafts()
	email := f.create(draft(drafts, "user@example.org", "friend@example.net"))["id"].(string)
	if e := f.submit(map[string]any{"identityId": f.identity("user@example.org"), "emailId": email}); e == nil || e["type"] != "forbiddenToSend" {
		t.Errorf("without a sender: %v", e)
	}
	_, out := f.call("Mailbox/get", map[string]any{"ids": []string{drafts}})
	if rights := out["list"].([]any)[0].(map[string]any)["myRights"].(map[string]any); rights["maySubmit"] != false {
		t.Errorf("rights %v", rights)
	}

	s := newSendingFixture(t)
	_, out = s.call("Mailbox/get", map[string]any{"ids": []string{s.mailbox("INBOX")}})
	if rights := out["list"].([]any)[0].(map[string]any)["myRights"].(map[string]any); rights["maySubmit"] != true {
		t.Errorf("rights with a sender %v", rights)
	}

	r := newFixture(t)
	name, out := r.call("EmailSubmission/set", map[string]any{"destroy": []string{"s1"}})
	if name != "error" || out["type"] != "accountReadOnly" {
		t.Errorf("a read-only account: %s %v", name, out)
	}
}

func TestWithoutFields(t *testing.T) {
	for in, want := range map[string]string{
		"From: a@example.org\r\nBcc: b@example.org,\r\n c@example.org\r\nTo: d@example.org\r\n\r\nBcc: in the body\r\n": "From: a@example.org\r\nTo: d@example.org\r\n\r\nBcc: in the body\r\n",
		"bcc : b@example.org\nSubject: x\n\nbody":      "Subject: x\n\nbody",
		"Subject: x\r\nBCC: b@example.org\r\n":         "Subject: x\r\n",
		"Bcc-Like: kept\r\nX-Bcc: kept\r\n\r\n":        "Bcc-Like: kept\r\nX-Bcc: kept\r\n\r\n",
		"Subject: x\r\n\tcontinued\r\nBcc: y\r\n\r\n.": "Subject: x\r\n\tcontinued\r\n\r\n.",
		"Resent-Bcc: r@example.org\r\n folded\r\nResent-To: kept@example.org\r\nBcc: b@example.org\r\n\r\nbody": "Resent-To: kept@example.org\r\n\r\nbody",
		"Bcc: b@example.org": "",
		"":                   "",
	} {
		if got := string(withoutFields([]byte(in), "Bcc", "Resent-Bcc")); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
	// A message with no such field is not copied.
	msg := []byte("Subject: x\r\n\r\nBcc: only in the body\r\n")
	if got := withoutFields(msg, "Bcc", "Resent-Bcc"); &got[0] != &msg[0] {
		t.Error("a message with nothing to take out was copied")
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
