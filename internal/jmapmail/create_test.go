package jmapmail

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
)

// create makes one message with Email/set and returns what was created, or
// fails the test.
func (f *fixture) create(email map[string]any) map[string]any {
	f.t.Helper()
	out := f.set(map[string]any{"create": map[string]any{"k1": email}})
	all, _ := out["created"].(map[string]any)
	created, _ := all["k1"].(map[string]any)
	if created == nil {
		f.t.Fatalf("not created: %v", out)
	}
	return created
}

// raw downloads a message as stored.
func (f *fixture) raw(id string) string {
	f.t.Helper()
	status, _, body := f.download(f.acct, "M"+id, "message.eml", "")
	if status != http.StatusOK {
		f.t.Fatalf("download: %d", status)
	}
	return string(body)
}

func TestCreateDraft(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	garden := f.mailbox("Projects/Garden")
	created := f.create(map[string]any{
		"mailboxIds": map[string]bool{garden: true},
		"keywords":   map[string]bool{"$draft": true, "$seen": true},
		"from":       []map[string]string{{"name": "Ünïcode User", "email": "user@example.org"}},
		"to":         []map[string]string{{"name": "Alice Example", "email": "alice@example.org"}},
		"subject":    "Café tomorrow?",
		"sentAt":     "2026-11-07T10:00:00+01:00",
		"inReplyTo":  []string{"plain@example.org"},
		"references": []string{"plain@example.org"},
		"textBody":   []map[string]any{{"partId": "t", "type": "text/plain"}},
		"bodyValues": map[string]any{"t": map[string]any{"value": "Yes,\nsee you at ten — or later.\n"}},
	})
	id := created["id"].(string)
	got := f.get(id, map[string]any{
		"properties":          []string{"mailboxIds", "keywords", "subject", "from", "to", "sentAt", "threadId", "textBody", "bodyValues", "messageId"},
		"fetchTextBodyValues": true,
	})
	plainThread := f.get(f.id("plain"), map[string]any{"properties": []string{"threadId"}})["threadId"]
	if asJSON(got["mailboxIds"]) != `{"`+garden+`":true}` || asJSON(got["keywords"]) != `{"$draft":true,"$seen":true}` ||
		got["subject"] != "Café tomorrow?" || asJSON(got["from"]) != `[{"email":"user@example.org","name":"Ünïcode User"}]` ||
		got["sentAt"] != "2026-11-07T10:00:00+01:00" || got["threadId"] != plainThread || got["threadId"] != created["threadId"] {
		t.Errorf("the draft: %v", got)
	}
	values := got["bodyValues"].(map[string]any)
	part := got["textBody"].([]any)[0].(map[string]any)["partId"].(string)
	if v := values[part].(map[string]any)["value"]; v != "Yes,\r\nsee you at ten — or later.\r\n" {
		t.Errorf("text %q", v)
	}
	mid := got["messageId"].([]any)[0].(string)
	if !strings.HasSuffix(mid, "@example.org") {
		t.Errorf("Message-ID %q: it should be made for the sender's domain", mid)
	}

	raw := f.raw(id)
	for _, want := range []string{"mime-version: 1.0\r\n", "content-type: text/plain; charset=utf-8\r\n",
		"content-transfer-encoding: quoted-printable\r\n", "in-reply-to: <plain@example.org>\r\n", "subject: =?"} {
		if !strings.Contains(strings.ToLower(raw), want) {
			t.Errorf("the message lacks %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "Café") || strings.Contains(raw, "\n\n") || strings.Contains(raw, "Ünïcode") {
		t.Errorf("the message has raw 8-bit text or bare line ends:\n%s", raw)
	}
	uids := f.serverFlagsUIDs("Projects/Garden")
	if len(uids) != 1 || !slices.Equal(f.serverFlags("Projects/Garden", uids[0]), []string{`\Draft`, `\Seen`}) {
		t.Errorf("on the server: %v", uids)
	}
}

func TestCreateWithAttachments(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	inbox := f.mailbox("INBOX")
	_, up := f.upload("image/png", attachment)
	created := f.create(map[string]any{
		"mailboxIds":  map[string]bool{inbox: true},
		"from":        []map[string]string{{"email": "user@example.org"}},
		"subject":     "Pictures",
		"textBody":    []map[string]any{{"partId": "t"}},
		"htmlBody":    []map[string]any{{"partId": "h"}},
		"attachments": []map[string]any{{"blobId": up["blobId"], "type": "image/png", "name": "garden photo.png"}},
		"bodyValues":  map[string]any{"t": map[string]any{"value": "See the picture."}, "h": map[string]any{"value": "<p>See the <b>picture</b>.</p>"}},
	})
	id := created["id"].(string)
	got := f.get(id, map[string]any{"properties": []string{"bodyStructure", "attachments", "hasAttachment"}})
	bs := got["bodyStructure"].(map[string]any)
	sub := bs["subParts"].([]any)
	if bs["type"] != "multipart/mixed" || len(sub) != 2 || sub[0].(map[string]any)["type"] != "multipart/alternative" {
		t.Fatalf("structure %v", asJSON(bs))
	}
	att := got["attachments"].([]any)
	if len(att) != 1 || got["hasAttachment"] != true {
		t.Fatalf("attachments %v", att)
	}
	a := att[0].(map[string]any)
	if a["name"] != "garden photo.png" || a["type"] != "image/png" || a["disposition"] != "attachment" {
		t.Errorf("the attachment %v", a)
	}
	status, _, body := f.download(f.acct, a["blobId"].(string), "photo.png", "image/png")
	if status != http.StatusOK || string(body) != string(attachment) {
		t.Errorf("the attachment downloaded: %d %q", status, body)
	}
}

// bodyStructure, with a part of another message as an attachment.
func TestCreateFromBodyStructure(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	orig := f.get(f.id("attachment"), map[string]any{"properties": []string{"attachments"}})["attachments"].([]any)[0].(map[string]any)
	created := f.create(map[string]any{
		"mailboxIds":           map[string]bool{f.mailbox("Sent"): true},
		"subject":              "Fwd: Photos",
		"messageId":            []string{"forward-1@example.org"},
		"header:X-Note:asText": "élan",
		"header:X-Raw":         " plain value",
		"bodyStructure": map[string]any{"type": "multipart/mixed", "subParts": []map[string]any{
			{"partId": "1", "type": "text/plain"},
			{"blobId": orig["blobId"], "type": orig["type"], "name": "forwarded.png", "disposition": "attachment"},
		}},
		"bodyValues": map[string]any{"1": map[string]any{"value": "Forwarding this."}},
	})
	id := created["id"].(string)
	raw := f.raw(id)
	for _, want := range []string{"message-id: <forward-1@example.org>\r\n", "x-raw: plain value\r\n", "x-note: =?utf-8?"} {
		if !strings.Contains(strings.ToLower(raw), want) {
			t.Errorf("the message lacks %q:\n%s", want, raw)
		}
	}
	att := f.get(id, map[string]any{"properties": []string{"attachments"}})["attachments"].([]any)[0].(map[string]any)
	_, _, body := f.download(f.acct, att["blobId"].(string), "x", "")
	if string(body) != string(attachment) {
		t.Errorf("the forwarded part: %q", body)
	}
}

func TestCreateRefuses(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	inbox := f.mailbox("INBOX")
	base := func(extra map[string]any) map[string]any {
		e := map[string]any{"mailboxIds": map[string]bool{inbox: true}}
		for k, v := range extra {
			e[k] = v
		}
		return e
	}
	text := []map[string]any{{"partId": "t"}}
	values := map[string]any{"t": map[string]any{"value": "x"}}
	deep := map[string]any{"partId": "t"}
	for range 12 {
		deep = map[string]any{"type": "multipart/mixed", "subParts": []any{deep}}
	}
	cases := []struct {
		name  string
		email map[string]any
		typ   string
		prop  string
	}{
		{"a server-set property", base(map[string]any{"id": "e1"}), "invalidProperties", "id"},
		{"no mailbox", map[string]any{}, "invalidProperties", "mailboxIds"},
		{"both body forms", base(map[string]any{"textBody": text, "bodyValues": values, "bodyStructure": map[string]any{"partId": "t"}}), "invalidProperties", "bodyStructure"},
		{"a missing body value", base(map[string]any{"textBody": text}), "invalidProperties", "bodyValues"},
		{"an unknown blob", base(map[string]any{"attachments": []map[string]any{{"blobId": "unothere"}}}), "blobNotFound", ""},
		{"html as text", base(map[string]any{"textBody": []map[string]any{{"partId": "t", "type": "text/html"}}, "bodyValues": values}), "invalidProperties", "textBody"},
		{"two text parts", base(map[string]any{"textBody": []map[string]any{{"partId": "t"}, {"partId": "t"}}, "bodyValues": values}), "invalidProperties", "textBody"},
		{"a bad address", base(map[string]any{"from": []map[string]string{{"email": "not an address"}}}), "invalidProperties", "from"},
		{"a subject over two lines", base(map[string]any{"subject": "one\r\nBcc: someone@example.org"}), "invalidProperties", "subject"},
		{"a raw header that starts a field", base(map[string]any{"header:X-A": "x\r\nBcc: someone@example.org"}), "invalidProperties", "header:X-A"},
		{"a header the server sets", base(map[string]any{"header:Content-Type": "text/html"}), "invalidProperties", "header:Content-Type"},
		{"a header form not supported", base(map[string]any{"header:X-A:asAddresses": "x"}), "invalidProperties", "header:X-A:asAddresses"},
		{"a bad message id", base(map[string]any{"messageId": []string{"no-at-sign"}}), "invalidProperties", "messageId"},
		{"a text part from a blob and a value", base(map[string]any{"bodyStructure": map[string]any{"partId": "t", "blobId": "u1"}, "bodyValues": values}), "invalidProperties", "bodyStructure"},
		{"a multipart with content", base(map[string]any{"bodyStructure": map[string]any{"type": "multipart/mixed", "partId": "t"}, "bodyValues": values}), "invalidProperties", "bodyStructure"},
		{"not a type", base(map[string]any{"bodyStructure": map[string]any{"type": "text", "partId": "t"}, "bodyValues": values}), "invalidProperties", "bodyStructure"},
		{"too deep", base(map[string]any{"bodyStructure": deep, "bodyValues": values}), "invalidProperties", "bodyStructure"},
		{"a null text part", base(map[string]any{"textBody": []any{nil}}), "invalidProperties", "textBody"},
		{"a null html part", base(map[string]any{"htmlBody": []any{nil}}), "invalidProperties", "htmlBody"},
		{"a null attachment", base(map[string]any{"textBody": text, "bodyValues": values, "attachments": []any{nil}}), "invalidProperties", "attachments"},
		{"a null part in a structure", base(map[string]any{"bodyStructure": map[string]any{"type": "multipart/mixed", "subParts": []any{map[string]any{"partId": "t"}, nil}}, "bodyValues": values}), "invalidProperties", "bodyStructure"},
		{"a null part in an attachment", base(map[string]any{"attachments": []any{map[string]any{"type": "multipart/mixed", "subParts": []any{nil}}}}), "invalidProperties", "bodyStructure"},
	}
	before := f.emailState()
	for _, tc := range cases {
		out := f.set(map[string]any{"create": map[string]any{"k1": tc.email}})
		e := setErr(out, "notCreated", "k1")
		if e["type"] != tc.typ || tc.prop != "" && asJSON(e["properties"]) != `["`+tc.prop+`"]` {
			t.Errorf("%s: %v", tc.name, out)
		}
	}
	if f.emailState() != before || slices.Contains(f.imap.Commands(), "APPEND") {
		t.Error("a refused creation changed something")
	}
}

// A message created with no body at all is an empty text.
func TestCreateEmpty(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	created := f.create(map[string]any{"mailboxIds": map[string]bool{f.mailbox("INBOX"): true}})
	raw := f.raw(created["id"].(string))
	if lower := strings.ToLower(raw); !strings.Contains(lower, "content-type: text/plain; charset=utf-8\r\n") || !strings.Contains(lower, "message-id: <") {
		t.Errorf("an empty message:\n%s", raw)
	}
}

func TestEmailCopy(t *testing.T) {
	f := newWritableFixture(t)
	for _, tc := range []struct {
		from, to, want string
	}{
		{f.acct, f.acct, "invalidArguments"},
		{"anothere", f.acct, "fromAccountNotFound"},
		{f.acct, "anothere", "accountNotFound"},
	} {
		name, out := f.call("Email/copy", map[string]any{"fromAccountId": tc.from, "accountId": tc.to,
			"create": map[string]any{"k1": map[string]any{"id": f.id("plain"), "mailboxIds": map[string]bool{f.mailbox("Sent"): true}}}})
		if errorType(name, out) != tc.want {
			t.Errorf("from %s to %s: %s %v", tc.from, tc.to, name, out)
		}
	}
}
