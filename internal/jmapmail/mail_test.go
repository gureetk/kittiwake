package jmapmail

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/imaptest"
)

func TestMailboxGet(t *testing.T) {
	f := newFixture(t)
	name, out := f.call("Mailbox/get", map[string]any{"ids": nil})
	if name != "Mailbox/get" || out["state"] == "" {
		t.Fatalf("%s %v", name, out)
	}
	byName := map[string]map[string]any{}
	for _, m := range out["list"].([]any) {
		m := m.(map[string]any)
		byName[m["name"].(string)] = m
	}
	inbox, sent, garden := byName["INBOX"], byName["Sent"], byName["Projects/Garden"]
	if inbox == nil || sent == nil || garden == nil {
		t.Fatalf("mailboxes %v", asJSON(out["list"]))
	}
	if inbox["role"] != "inbox" || sent["role"] != "sent" || garden["role"] != nil {
		t.Errorf("roles %v %v %v", inbox["role"], sent["role"], garden["role"])
	}
	// Projects is not listed by the server, so Garden hangs from the top
	// and keeps the part of its path that has no mailbox of its own.
	if _, ok := byName["Garden"]; ok || garden["parentId"] != nil {
		t.Errorf("garden %v", garden)
	}
	if inbox["totalEmails"] != float64(4) || inbox["unreadEmails"] != float64(3) || inbox["totalThreads"] != float64(4) {
		t.Errorf("inbox counts %v", asJSON(inbox))
	}
	// The reply in Sent is unread, so the thread it shares with the first
	// message in the inbox counts as unread there too.
	if inbox["unreadThreads"] != float64(4) {
		t.Errorf("inbox unread threads %v", inbox["unreadThreads"])
	}
	if inbox["isSubscribed"] != true || sent["isSubscribed"] != false {
		t.Errorf("subscriptions %v %v", inbox["isSubscribed"], sent["isSubscribed"])
	}
	if r := inbox["myRights"].(map[string]any); r["mayReadItems"] != true || r["mayAddItems"] != false || r["mayDelete"] != false {
		t.Errorf("rights %v", r)
	}
	if inbox["sortOrder"].(float64) >= sent["sortOrder"].(float64) || sent["sortOrder"].(float64) >= garden["sortOrder"].(float64) {
		t.Errorf("sort orders %v %v %v", inbox["sortOrder"], sent["sortOrder"], garden["sortOrder"])
	}

	_, out = f.call("Mailbox/get", map[string]any{"ids": []string{inbox["id"].(string), "m-nope"}, "properties": []string{"name"}})
	if got := asJSON(out["list"]); got != `[{"id":"`+inbox["id"].(string)+`","name":"INBOX"}]` || asJSON(out["notFound"]) != `["m-nope"]` {
		t.Errorf("by id: %s, not found %v", got, out["notFound"])
	}
	if name, out := f.call("Mailbox/get", map[string]any{"properties": []string{"nope"}}); errorType(name, out) != "invalidArguments" {
		t.Errorf("an unknown property: %s %v", name, out)
	}
	if name, out := f.call("Mailbox/get", map[string]any{"accountId": "nope"}); errorType(name, out) != "accountNotFound" {
		t.Errorf("an unknown account: %s %v", name, out)
	}
}

func TestEmailQuery(t *testing.T) {
	f := newFixture(t)
	inbox := f.mailbox("INBOX")
	ids := func(out map[string]any) []string {
		var s []string
		for _, id := range out["ids"].([]any) {
			s = append(s, id.(string))
		}
		return s
	}
	newestFirst := []map[string]any{{"property": "receivedAt", "isAscending": false}}
	_, out := f.call("Email/query", map[string]any{"filter": map[string]any{"inMailbox": inbox}, "sort": newestFirst, "calculateTotal": true})
	want := []string{f.id("related"), f.id("attachment"), f.id("alternative"), f.id("plain")}
	if got := ids(out); !slices.Equal(got, want) || out["total"] != float64(4) || out["position"] != float64(0) || out["queryState"] == "" {
		t.Fatalf("inbox query %v, want %v", out, want)
	}
	if out["canCalculateChanges"] != true {
		t.Errorf("canCalculateChanges %v", out["canCalculateChanges"])
	}

	// Paging, by position and by anchor.
	_, out = f.call("Email/query", map[string]any{"filter": map[string]any{"inMailbox": inbox}, "sort": newestFirst, "position": 1, "limit": 2})
	if got := ids(out); !slices.Equal(got, want[1:3]) || out["position"] != float64(1) {
		t.Errorf("position 1, limit 2: %v", out)
	}
	_, out = f.call("Email/query", map[string]any{"filter": map[string]any{"inMailbox": inbox}, "sort": newestFirst, "position": -1})
	if got := ids(out); !slices.Equal(got, want[3:]) {
		t.Errorf("position -1: %v", out)
	}
	_, out = f.call("Email/query", map[string]any{"filter": map[string]any{"inMailbox": inbox}, "sort": newestFirst, "anchor": want[2], "anchorOffset": -1, "limit": 2})
	if got := ids(out); !slices.Equal(got, want[1:3]) || out["position"] != float64(1) {
		t.Errorf("by anchor: %v", out)
	}
	if name, out := f.call("Email/query", map[string]any{"anchor": "e-nope"}); errorType(name, out) != "anchorNotFound" {
		t.Errorf("a missing anchor: %s %v", name, out)
	}

	// Threads collapse across folders: the reply in Sent is the newest of
	// its thread.
	_, out = f.call("Email/query", map[string]any{"sort": newestFirst, "collapseThreads": true})
	got := ids(out)
	if len(got) != 4 || slices.Contains(got, f.id("plain")) || !slices.Contains(got, f.id("reply")) {
		t.Errorf("collapsed threads %v", got)
	}

	// Keywords from the index, text from the server.
	_, out = f.call("Email/query", map[string]any{"filter": map[string]any{"hasKeyword": "$seen"}})
	if got := ids(out); !slices.Equal(got, []string{f.id("plain")}) {
		t.Errorf("seen: %v", got)
	}
	_, out = f.call("Email/query", map[string]any{"filter": map[string]any{"operator": "AND", "conditions": []any{
		map[string]any{"inMailbox": inbox}, map[string]any{"subject": "photos"},
	}}})
	if got := ids(out); !slices.Equal(got, []string{f.id("attachment")}) {
		t.Errorf("subject search: %v", got)
	}
	_, out = f.call("Email/query", map[string]any{"filter": map[string]any{"from": "alice"}, "sort": newestFirst})
	if got := ids(out); !slices.Equal(got, []string{f.id("attachment"), f.id("plain")}) {
		t.Errorf("from search: %v", got)
	}
	_, out = f.call("Email/query", map[string]any{"filter": map[string]any{"operator": "NOT", "conditions": []any{map[string]any{"text": "news"}}}})
	if got := ids(out); slices.Contains(got, f.id("alternative")) || len(got) != 4 {
		t.Errorf("not text: %v", got)
	}

	for _, bad := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"sort": []map[string]any{{"property": "subject"}}}, "unsupportedSort"},
		{map[string]any{"filter": map[string]any{"hasAttachment": true}}, "unsupportedFilter"},
		{map[string]any{"filter": map[string]any{"operator": "XOR", "conditions": []any{}}}, "unsupportedFilter"},
		{map[string]any{"limit": -1}, "invalidArguments"},
		{map[string]any{"filter": map[string]any{"header": []string{"a", "b", "c"}}}, "invalidArguments"},
	} {
		if name, out := f.call("Email/query", bad.args); errorType(name, out) != bad.want {
			t.Errorf("%v: %s %v, want %s", bad.args, name, out, bad.want)
		}
	}
}

func TestEmailGetHeaders(t *testing.T) {
	f := newFixture(t)
	m := f.get(f.id("plain"), map[string]any{"properties": []string{
		"blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt",
		"messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt",
		"header:X-Mailer", "header:Subject:asText", "header:List-Unsubscribe:asURLs", "header:Cc:asGroupedAddresses", "header:Received:all",
	}})
	want := map[string]string{
		"blobId":                         `"M` + f.id("plain") + `"`,
		"mailboxIds":                     `{"` + f.mailbox("INBOX") + `":true}`,
		"keywords":                       `{"$seen":true,"$work":true}`,
		"size":                           asJSON(len(plainMsg)),
		"messageId":                      `["plain@example.org"]`,
		"inReplyTo":                      `null`,
		"references":                     `null`,
		"sender":                         `null`,
		"from":                           `[{"email":"alice@example.org","name":"Alice Example"}]`,
		"to":                             `[{"email":"user@example.org","name":"User"},{"email":"bob@example.org","name":"Bob, Jr."}]`,
		"cc":                             `[{"email":"carol@example.org","name":null},{"email":"dave@example.org","name":null}]`,
		"subject":                        `"Café on Friday"`,
		"sentAt":                         `"2026-11-03T10:00:00+01:00"`,
		"header:X-Mailer":                `" Synthetic 1.0"`,
		"header:Subject:asText":          `"Café on Friday"`,
		"header:List-Unsubscribe:asURLs": `["mailto:leave@example.org","https://example.org/leave"]`,
		"header:Cc:asGroupedAddresses":   `[{"addresses":[{"email":"carol@example.org","name":null},{"email":"dave@example.org","name":null}],"name":"Team"}]`,
		"header:Received:all":            `[]`,
	}
	for k, v := range want {
		if got := asJSON(m[k]); got != v {
			t.Errorf("%s = %s, want %s", k, got, v)
		}
	}
	if !regexp.MustCompile(`^"20\d\d-\d\d-\d\dT\d\d:\d\d:\d\dZ"$`).MatchString(asJSON(m["receivedAt"])) {
		t.Errorf("receivedAt %v", m["receivedAt"])
	}

	// The reply is in the same thread, and its headers say whom it answers.
	r := f.get(f.id("reply"), map[string]any{"properties": []string{"threadId", "inReplyTo", "references", "headers"}})
	if r["threadId"] != m["threadId"] || asJSON(r["inReplyTo"]) != `["plain@example.org"]` {
		t.Errorf("reply %v", asJSON(r))
	}
	if h := asJSON(r["headers"]); !strings.Contains(h, `{"name":"Content-Type","value":" text/plain; charset=windows-1251"}`) {
		t.Errorf("headers %s", h)
	}

	if name, out := f.call("Email/get", map[string]any{"ids": []string{f.id("plain")}, "properties": []string{"header:"}}); errorType(name, out) != "invalidArguments" {
		t.Errorf("a malformed header property: %s %v", name, out)
	}
	if name, out := f.call("Email/get", map[string]any{"ids": nil}); errorType(name, out) != "requestTooLarge" {
		t.Errorf("every message at once: %s %v", name, out)
	}
	_, out := f.call("Email/get", map[string]any{"ids": []string{"e-nope", f.id("plain"), f.id("plain")}, "properties": []string{"subject"}})
	if len(out["list"].([]any)) != 1 || asJSON(out["notFound"]) != `["e-nope"]` {
		t.Errorf("duplicates and unknown ids: %v", out)
	}
}

func TestEmailGetBodies(t *testing.T) {
	f := newFixture(t)

	// Defaults: the plain message.
	m := f.get(f.id("plain"), map[string]any{"fetchTextBodyValues": true})
	if m["preview"] != "Shall we meet at the café? See you." || m["hasAttachment"] != false {
		t.Errorf("plain: preview %q, hasAttachment %v", m["preview"], m["hasAttachment"])
	}
	if got := asJSON(m["textBody"]); !strings.Contains(got, `"partId":"1"`) || !strings.Contains(got, `"type":"text/plain"`) || !strings.Contains(got, `"charset":"us-ascii"`) {
		t.Errorf("plain text body %s", got)
	}
	if got := asJSON(m["bodyValues"]); got != `{"1":{"isEncodingProblem":false,"isTruncated":false,"value":"Shall we meet at the café?\r\nSee you.\r\n"}}` {
		t.Errorf("plain body values %s", got)
	}

	// A character set other than UTF-8.
	r := f.get(f.id("reply"), map[string]any{"properties": []string{"bodyValues", "preview"}, "fetchAllBodyValues": true})
	if got := r["bodyValues"].(map[string]any)["1"].(map[string]any)["value"]; got != "Привет\r\n" || r["preview"] != "Привет" {
		t.Errorf("windows-1251: %q, preview %q", got, r["preview"])
	}

	// Text and HTML alternatives, quoted-printable, and limits.
	a := f.get(f.id("alternative"), map[string]any{"properties": []string{"textBody", "htmlBody", "attachments", "bodyValues", "preview", "bodyStructure"},
		"fetchTextBodyValues": true, "fetchHTMLBodyValues": true, "maxBodyValueBytes": 14})
	if got := asJSON(a["textBody"]); !strings.Contains(got, `"partId":"1"`) || strings.Contains(got, `"partId":"2"`) {
		t.Errorf("alternative text body %s", got)
	}
	if got := asJSON(a["htmlBody"]); !strings.Contains(got, `"partId":"2"`) || strings.Contains(got, `"partId":"1"`) {
		t.Errorf("alternative html body %s", got)
	}
	values := a["bodyValues"].(map[string]any)
	if v := values["1"].(map[string]any); v["value"] != "Plain news —" || v["isTruncated"] != true {
		t.Errorf("text value %v; want it cut to 14 bytes, just after the dash", v)
	}
	if v := values["2"].(map[string]any); v["isTruncated"] != true || len(v["value"].(string)) > 14 {
		t.Errorf("html value %v", v)
	}
	if a["preview"] != "Plain news — with a dash." {
		t.Errorf("preview %q", a["preview"])
	}
	bs := a["bodyStructure"].(map[string]any)
	if bs["type"] != "multipart/alternative" || bs["partId"] != nil || bs["blobId"] != nil || len(bs["subParts"].([]any)) != 2 {
		t.Errorf("body structure %s", asJSON(bs))
	}

	// An attachment.
	p := f.get(f.id("attachment"), map[string]any{"properties": []string{"attachments", "hasAttachment", "preview"},
		"bodyProperties": []string{"partId", "blobId", "name", "type", "disposition", "size", "header:X-Part-Note:asText", "headers"}})
	if p["hasAttachment"] != true || p["preview"] != "Here is the photo." {
		t.Errorf("attachment message %v", asJSON(p))
	}
	att := p["attachments"].([]any)
	if len(att) != 1 {
		t.Fatalf("attachments %v", att)
	}
	png := att[0].(map[string]any)
	if png["partId"] != "2" || png["name"] != "beach.png" || png["type"] != "image/png" || png["disposition"] != "attachment" {
		t.Errorf("attachment %v", asJSON(png))
	}
	if png["header:X-Part-Note:asText"] != "synthetic" || !strings.Contains(asJSON(png["headers"]), "Content-Transfer-Encoding") {
		t.Errorf("attachment headers %v", asJSON(png))
	}
	if size := png["size"].(float64); size < float64(len(attachment))-4 || size > float64(len(attachment))+4 {
		t.Errorf("attachment size %v, want about %d", size, len(attachment))
	}
	if _, ok := png["charset"]; ok {
		t.Error("a property that was not asked for is there")
	}

	// An HTML message with an inline image: the image is part of the
	// HTML body, and also an attachment for clients that show only text.
	rel := f.get(f.id("related"), map[string]any{"properties": []string{"textBody", "htmlBody", "attachments", "preview"}})
	if got := asJSON(rel["htmlBody"]); !strings.Contains(got, `"partId":"1"`) || strings.Contains(got, `"partId":"2"`) {
		t.Errorf("related html body %s", got)
	}
	if got := asJSON(rel["attachments"]); !strings.Contains(got, `"cid":"logo@example.org"`) {
		t.Errorf("related attachments %s", got)
	}
	if rel["preview"] != "Thanks" {
		t.Errorf("related preview %q", rel["preview"])
	}

	// Bodies once read are kept: asking again opens no more messages.
	before := strings.Count(f.imap.Transcript(), "BODYSTRUCTURE")
	f.get(f.id("attachment"), map[string]any{"properties": []string{"attachments", "preview"}})
	if strings.Count(f.imap.Transcript(), "BODYSTRUCTURE") != before {
		t.Error("the structure was fetched again")
	}
}

func TestThreadAndIdentity(t *testing.T) {
	f := newFixture(t)
	m := f.get(f.id("plain"), map[string]any{"properties": []string{"threadId"}})
	_, out := f.call("Thread/get", map[string]any{"ids": []string{m["threadId"].(string), "t-nope"}})
	if got := asJSON(out["list"]); got != `[{"emailIds":["`+f.id("plain")+`","`+f.id("reply")+`"],"id":"`+m["threadId"].(string)+`"}]` {
		t.Errorf("thread %s", got)
	}
	if asJSON(out["notFound"]) != `["t-nope"]` || out["state"] == "" {
		t.Errorf("thread answer %v", out)
	}

	_, out = f.call("Identity/get", map[string]any{"ids": nil})
	list := out["list"].([]any)
	if len(list) != 2 {
		t.Fatalf("identities %v", out)
	}
	id := list[0].(map[string]any)
	if id["email"] != "user@example.org" || id["name"] != "User" || id["mayDelete"] != false {
		t.Errorf("identity %v", id)
	}
}

// A client lists a mailbox, then fetches what it needs by back-reference,
// the way JMAP clients usually start.
func TestClientFlow(t *testing.T) {
	f := newFixture(t)
	r := f.request([]any{
		[]any{"Mailbox/get", map[string]any{"accountId": f.acct, "ids": nil}, "0"},
		[]any{"Email/query", map[string]any{"accountId": f.acct, "filter": map[string]any{"inMailbox": f.mailbox("INBOX")},
			"sort": []any{map[string]any{"property": "receivedAt", "isAscending": false}}, "collapseThreads": true, "limit": 30}, "1"},
		[]any{"Email/get", map[string]any{"accountId": f.acct, "#ids": map[string]any{"resultOf": "1", "name": "Email/query", "path": "/ids"},
			"properties": []string{"threadId"}}, "2"},
		[]any{"Thread/get", map[string]any{"accountId": f.acct, "#ids": map[string]any{"resultOf": "2", "name": "Email/get", "path": "/list/*/threadId"}}, "3"},
		[]any{"Email/get", map[string]any{"accountId": f.acct, "#ids": map[string]any{"resultOf": "3", "name": "Thread/get", "path": "/list/*/emailIds"},
			"properties": []string{"subject", "from", "receivedAt", "keywords", "preview", "hasAttachment"}}, "4"},
	})
	names := []string{}
	for _, resp := range r {
		names = append(names, resp[0].(string))
	}
	if !slices.Equal(names, []string{"Mailbox/get", "Email/query", "Email/get", "Thread/get", "Email/get"}) {
		t.Fatalf("responses %v", asJSON(r))
	}
	emails := r[4][1].(map[string]any)["list"].([]any)
	if len(emails) != 5 {
		t.Fatalf("%d messages in the threads of the inbox, want 5 (the reply in Sent too)", len(emails))
	}
}

func TestDownload(t *testing.T) {
	f := newFixture(t)
	id := f.id("attachment")

	status, h, body := f.download(f.acct, messageBlob(id), "photos.eml", "message/rfc822")
	if status != http.StatusOK || string(body) != attachmentMsg || h.Get("Content-Type") != "message/rfc822" {
		t.Errorf("whole message: %d %q %q", status, h.Get("Content-Type"), body)
	}
	status, h, body = f.download(f.acct, partBlob(id, "2"), "beach.png", "image/png")
	if status != http.StatusOK || string(body) != string(attachment) {
		t.Errorf("attachment: %d %q", status, body)
	}
	if got := h.Get("Content-Disposition"); got != `attachment; filename=beach.png` {
		t.Errorf("disposition %q", got)
	}
	if h.Get("Content-Security-Policy") == "" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", h)
	}
	_, h, _ = f.download(f.acct, partBlob(id, "2"), "x", "text/html")
	if h.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("a type a browser would run was given: %q", h.Get("Content-Type"))
	}
	_, h, _ = f.download(f.acct, partBlob(id, "2"), "x", "")
	if h.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("no type: %q", h.Get("Content-Type"))
	}
	for _, bad := range [][2]string{
		{f.acct, partBlob(id, "9")}, {f.acct, "Pnope_1"}, {f.acct, "X" + id}, {f.acct, "P" + id + "_0"}, {"a-other", messageBlob(id)},
	} {
		if status, _, _ := f.download(bad[0], bad[1], "x", ""); status != http.StatusNotFound {
			t.Errorf("%v: status %d", bad, status)
		}
	}

	// Reading leaves the message unread, and nothing but reading was sent.
	contents, _, _ := f.idx.Emails(t.Context(), []string{id})
	if len(contents) != 1 || contents[0].Flags != 0 {
		t.Errorf("flags after downloads: %v", contents)
	}
	allowed := []string{"CAPABILITY", "AUTHENTICATE", "LOGIN", "LIST", "STATUS", "EXAMINE", "UID FETCH", "UID SEARCH", "LOGOUT"}
	for _, cmd := range f.imap.Commands() {
		if !slices.Contains(allowed, cmd) {
			t.Errorf("sent %s", cmd)
		}
	}
	for _, line := range regexp.MustCompile(`(?m)^T[0-9]+ UID FETCH .*$`).FindAllString(f.imap.Transcript(), -1) {
		if strings.Contains(strings.ToUpper(line), "BODY[") {
			t.Errorf("a fetch that would mark the message seen: %s", line)
		}
	}
}

// A message that is gone from the server, before the index has noticed, is
// not found, and the index is asked to catch up.
func TestGoneMessage(t *testing.T) {
	f := newFixture(t)
	id := f.id("alternative")
	f.imap.Remove("INBOX", f.uids["alternative"])
	_, out := f.call("Email/get", map[string]any{"ids": []string{id}, "properties": []string{"preview"}})
	if asJSON(out["notFound"]) != `["`+id+`"]` || f.stale.Load() == 0 {
		t.Errorf("answer %v, stale %d", out, f.stale.Load())
	}
	if status, _, _ := f.download(f.acct, messageBlob(id), "x", ""); status != http.StatusNotFound {
		t.Errorf("download: %d", status)
	}
	f.sweep()
	if _, out := f.call("Email/get", map[string]any{"ids": []string{id}, "properties": []string{"subject"}}); asJSON(out["notFound"]) != `["`+id+`"]` {
		t.Errorf("after a sweep: %v", out)
	}
}

// When the mail server does not answer, what the index holds can still be
// read.
func TestServerDown(t *testing.T) {
	f := newFixture(t)
	release := f.imap.Hold()
	defer release()
	f.imap.DropConnections()
	// Header properties come from the index.
	if m := f.get(f.id("plain"), map[string]any{"properties": []string{"subject"}}); m["subject"] != "Café on Friday" {
		t.Errorf("subject %v", m["subject"])
	}
}

// The log names methods, never what a message says or who it is from.
func TestLogsHoldNoMailContent(t *testing.T) {
	f := newFixture(t)
	f.get(f.id("plain"), map[string]any{"fetchAllBodyValues": true, "properties": []string{"subject", "from", "bodyValues", "preview", "header:X-Mailer"}})
	f.call("Email/query", map[string]any{"filter": map[string]any{"subject": "Photos"}})
	logs := f.logs.String()
	for _, private := range []string{"Café", "Caf=E9", "alice", "Shall we", "Synthetic", "Photos"} {
		if strings.Contains(logs, private) {
			t.Errorf("the log holds %q:\n%s", private, logs)
		}
	}
}

// Fetching the structure and preview of several messages opens each
// folder once, and not once for every read: a structure and a section of
// a message cannot change, and the folder is still open from the read
// before.
func TestEmailGetOpensAFolderOnce(t *testing.T) {
	f := newFixture(t)
	var ids []string
	for _, name := range []string{"plain", "alternative", "attachment", "related", "reply"} {
		ids = append(ids, f.id(name))
	}
	before := len(f.imap.Commands())
	_, out := f.call("Email/get", map[string]any{"ids": ids, "properties": []string{"preview"}})
	list, _ := out["list"].([]any)
	if len(list) != len(ids) {
		t.Fatalf("Email/get found %d of %d: %v", len(list), len(ids), out)
	}
	for _, e := range list {
		if p, _ := e.(map[string]any)["preview"].(string); p == "" {
			t.Errorf("no preview: %v", e)
		}
	}
	sent := f.imap.Commands()[before:]
	examines := slices.DeleteFunc(slices.Clone(sent), func(c string) bool { return c != "EXAMINE" })
	fetches := slices.DeleteFunc(slices.Clone(sent), func(c string) bool { return c != "UID FETCH" })
	t.Logf("%d commands: %d EXAMINE, %d UID FETCH", len(sent), len(examines), len(fetches))
	// INBOX and Sent, at most once each, for a structure and a preview of
	// each of five messages.
	if len(examines) > 2 || len(fetches) != 2*len(ids) {
		t.Errorf("sent %v", sent)
	}
}

// readFrom has the account read content from a scripted server from now
// on, while changes still go to the fixture's server. The scripted server
// knows the fixture's folders, and answers each fetch with fetch, given
// the fetch's tag and the UID asked for; fetch returns false to hang up.
func (f *fixture) readFrom(fetch func(c *imaptest.Conn, tag, uid string) bool) *imaptest.Scripted {
	f.t.Helper()
	srv := imaptest.NewScripted(f.t, func(c *imaptest.Conn) {
		c.Send("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready")
		for {
			tag, name, args, ok := c.Command()
			if !ok {
				return
			}
			line := "OK done"
			switch name {
			case "AUTHENTICATE":
				line = "OK [CAPABILITY IMAP4rev1] logged in"
			case "EXAMINE":
				box, _, err := f.idx.Folder(context.Background(), strings.Trim(args, `"`))
				if err != nil || box == nil {
					line = "NO [NONEXISTENT] no such folder"
					break
				}
				c.Send("* 4 EXISTS", fmt.Sprintf("* OK [UIDVALIDITY %d] ok", box.UIDValidity), "* OK [UIDNEXT 99] ok")
			case "UID FETCH":
				uid, _, _ := strings.Cut(args, " ")
				if !fetch(c, tag, uid) {
					c.Close()
					return
				}
				continue
			}
			c.Send(tag + " " + line)
		}
	})
	reader, err := imapread.New(imapread.Options{
		Account: "personal", Addr: srv.Addr(), Username: imaptest.Username,
		Password: func() (string, error) { return imaptest.Password, nil }, TLSConfig: srv.TLSConfig(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(reader.Close)
	f.src.Reader = reader
	return srv
}

// A part whose content stops partway, because the mail server went away,
// is not passed off as the whole of it: not in a download, nor in a
// message made with it.
func TestAPartCutShortIsNotPassedOff(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	id := f.id("attachment")
	orig := f.get(id, map[string]any{"properties": []string{"attachments"}})["attachments"].([]any)[0].(map[string]any)
	encoded := base64.StdEncoding.EncodeToString(attachment)
	broken := f.readFrom(func(c *imaptest.Conn, tag, uid string) bool {
		c.Send(fmt.Sprintf("* 3 FETCH (UID %s BODY[2] {%d}", uid, len(encoded)), encoded[:16])
		return false
	})

	req, _ := http.NewRequest("GET", f.http.URL+"/jmap/download/"+f.acct+"/"+partBlob(id, "2")+"/beach.png", nil)
	req.SetBasicAuth(imaptest.Username, f.password)
	res, err := http.DefaultClient.Do(req)
	if err == nil {
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err == nil && res.StatusCode == http.StatusOK {
			t.Errorf("a download cut short ended as if whole: %q", body)
		}
	}

	_, out := f.call("Email/set", map[string]any{"create": map[string]any{"k1": map[string]any{
		"mailboxIds": map[string]bool{f.mailbox("Sent"): true},
		"subject":    "Fwd: Photos",
		"attachments": []map[string]any{
			{"blobId": orig["blobId"], "type": orig["type"], "name": "forwarded.png"},
		},
	}}})
	if created, _ := out["created"].(map[string]any); created["k1"] != nil {
		t.Errorf("a message was made with a part cut short: %v", out)
	}
	if slices.Contains(f.imap.Commands(), "APPEND") {
		t.Error("a message with a part cut short was added to the mailbox")
	}
	if broken.Count("UID FETCH") == 0 {
		t.Error("the part was never asked for")
	}
}

// Some servers answer a fetch of a message that has gone with an empty
// section and then NO. That is not the message's text.
func TestAnEmptySectionRefusedIsNotTheText(t *testing.T) {
	f := newFixture(t)
	id := f.id("plain")
	f.get(id, map[string]any{"properties": []string{"textBody"}}) // the structure is kept
	f.readFrom(func(c *imaptest.Conn, tag, uid string) bool {
		c.Send(fmt.Sprintf("* 1 FETCH (UID %s BODY[] {0}", uid), ")", tag+" NO gone")
		return true
	})
	name, out := f.call("Email/get", map[string]any{"ids": []string{id}, "properties": []string{"bodyValues"}, "fetchTextBodyValues": true})
	if name == "Email/get" {
		t.Errorf("the text of a message read as nothing: %v", out)
	}
}
