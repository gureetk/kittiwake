package jmapmail

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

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

func TestWithoutField(t *testing.T) {
	for in, want := range map[string]string{
		"From: a@example.org\r\nBcc: b@example.org,\r\n c@example.org\r\nTo: d@example.org\r\n\r\nBcc: in the body\r\n": "From: a@example.org\r\nTo: d@example.org\r\n\r\nBcc: in the body\r\n",
		"bcc : b@example.org\nSubject: x\n\nbody":      "Subject: x\n\nbody",
		"Subject: x\r\nBCC: b@example.org\r\n":         "Subject: x\r\n",
		"Bcc-Like: kept\r\nX-Bcc: kept\r\n\r\n":        "Bcc-Like: kept\r\nX-Bcc: kept\r\n\r\n",
		"Subject: x\r\n\tcontinued\r\nBcc: y\r\n\r\n.": "Subject: x\r\n\tcontinued\r\n\r\n.",
	} {
		if got := string(withoutField([]byte(in), "Bcc")); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
