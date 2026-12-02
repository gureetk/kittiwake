package jmapmail

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/jmap"
)

// fetches counts the fetches the mail server has been asked for.
func (f *fixture) fetches() int {
	n := 0
	for _, c := range f.imap.Commands() {
		if c == "UID FETCH" {
			n++
		}
	}
	return n
}

// A message is put together from parts the client names, and it may name
// one of them as often as it likes. The size allowed is held to while the
// message is built: the parts past it are not even fetched.
func TestCreateIsHeldToTheSizeAllowed(t *testing.T) {
	const allowed = 4000
	f := newFixtureWith(t, fixtureOptions{writable: true, limits: func() jmap.Limits {
		l := jmap.DefaultLimits
		l.MaxSizeUpload = allowed
		return l
	}()})
	whole := messageBlob(f.id("attachment"))
	size := int(f.get(f.id("attachment"), map[string]any{"properties": []string{"size"}})["size"].(float64))
	if size < 300 || size > allowed/3 {
		t.Fatalf("the message used as a part is %d bytes, which does not suit this test", size)
	}
	email := func(times int) map[string]any {
		var parts []map[string]any
		for range times {
			parts = append(parts, map[string]any{"blobId": whole, "type": "application/octet-stream", "name": "again.eml"})
		}
		return map[string]any{
			"mailboxIds":  map[string]bool{f.mailbox("Projects/Garden"): true},
			"subject":     "The same thing many times",
			"attachments": parts,
		}
	}

	f.create(email(2)) // under the limit: made as ever

	before := f.fetches()
	out := f.set(map[string]any{"create": map[string]any{"k1": email(200)}})
	if e := setErr(out, "notCreated", "k1"); e["type"] != "tooLarge" {
		t.Fatalf("200 copies of a part: %v", out)
	}
	// Base64 makes each copy a third larger, so the limit is passed well
	// within allowed/size copies.
	if got, most := f.fetches()-before, allowed/size+1; got > most {
		t.Errorf("%d parts were fetched for a message that could hold %d at most", got, most)
	}
}

// One Email/get returns so much text and no more, however many messages
// and parts it is asked for; what is left out is marked as cut.
func TestBodyValuesOfACallAreBounded(t *testing.T) {
	f := newFixture(t)
	names := []string{"plain", "alternative", "reply"}
	get := func() (total int, cut int, values map[string]map[string]any) {
		t.Helper()
		var ids []string
		for _, n := range names {
			ids = append(ids, f.id(n))
		}
		_, out := f.call("Email/get", map[string]any{"ids": ids, "properties": []string{"bodyValues"}, "fetchAllBodyValues": true})
		list := out["list"].([]any)
		if len(list) != len(names) {
			t.Fatalf("found %d of %d messages: %v", len(list), len(names), out)
		}
		values = map[string]map[string]any{}
		for _, m := range list {
			m := m.(map[string]any)
			name := names[slices.Index(ids, m["id"].(string))]
			for part, v := range m["bodyValues"].(map[string]any) {
				v := v.(map[string]any)
				values[name+"/"+part] = v
				total += len(v["value"].(string))
				if v["isTruncated"] == true {
					cut++
				}
			}
		}
		return total, cut, values
	}

	all, cut, values := get()
	if cut != 0 || len(values) < 4 {
		t.Fatalf("with room for everything, %d of %d values are cut", cut, len(values))
	}

	const room = 30
	saved := maxValuesPerGet
	maxValuesPerGet = room
	t.Cleanup(func() { maxValuesPerGet = saved })
	total, cut, bounded := get()
	if total > room || total == 0 {
		t.Errorf("%d bytes of text came back with room for %d (and %d without a limit)", total, room, all)
	}
	if len(bounded) != len(values) || cut < len(values)-1 {
		t.Errorf("%d values, %d of them marked as cut: %v", len(bounded), cut, bounded)
	}
	for key, v := range bounded {
		if whole := values[key]["value"].(string); v["isTruncated"] != true && v["value"] != whole {
			t.Errorf("%s is shorter than it was and not marked: %q for %q", key, v["value"], whole)
		}
	}
}

// One Email/get holds so much header text and no more: the header blocks
// it fetches, and each copy of their fields it returns, whether under
// "headers" or under "header:" properties, of messages or of their parts.
// A call that would hold more fails, rather than return fields cut short.
func TestHeaderTextOfACallIsBounded(t *testing.T) {
	f := newFixture(t)
	block := func(msg string) string { return msg[:strings.Index(msg, "\r\n\r\n")+4] }
	text := func(header, name string) int {
		return headerProperty{name: name}.text(parseHeader([]byte(header)))
	}
	plain := block(plainMsg)
	names := func(props ...string) int {
		n := 0
		for _, p := range props {
			n += len(p)
		}
		return n
	}
	// The MIME headers of the two parts of attachmentMsg.
	textPart := "Content-Type: text/plain; charset=utf-8\r\n\r\n"
	imagePart := block(attachmentMsg[strings.Index(attachmentMsg, "--mix\r\nContent-Type: image")+len("--mix\r\n"):])
	tests := []struct {
		name string
		msg  string
		args map[string]any
		need int
	}{
		{"all of a header", "plain", map[string]any{"properties": []string{"headers"}},
			len(plain) + headerText(parseHeader([]byte(plain)))},
		{"a field the index does not keep, three times over", "plain",
			map[string]any{"properties": []string{"header:X-Mailer", "header:x-mailer", "header:X-MAILER:asText"}},
			len(plain) + 3*text(plain, "X-Mailer") + names("header:X-Mailer", "header:x-mailer", "header:X-MAILER:asText")},
		{"a field the index keeps, many times over", "plain",
			map[string]any{"properties": []string{"header:To", "header:to", "header:TO", "header:tO:all"}},
			4*text(plain, "To") + names("header:To", "header:to", "header:TO", "header:tO:all")},
		{"the headers of parts", "attachment",
			map[string]any{"properties": []string{"bodyStructure"}, "bodyProperties": []string{"headers"}},
			len(textPart) + headerText(parseHeader([]byte(textPart))) + len(imagePart) + headerText(parseHeader([]byte(imagePart)))},
		{"a field of parts, twice over", "attachment",
			map[string]any{"properties": []string{"attachments"}, "bodyProperties": []string{"header:X-Part-Note", "header:x-part-note:all"}},
			len(imagePart) + 2*text(imagePart, "X-Part-Note") + names("header:X-Part-Note", "header:x-part-note:all")},
		{"a field that is not there, many times over", "plain",
			map[string]any{"properties": []string{"header:X-None", "header:x-none", "header:X-NONE"}},
			len(plain) + names("header:X-None", "header:x-none", "header:X-NONE")},
	}
	saved := maxHeadersPerGet
	t.Cleanup(func() { maxHeadersPerGet = saved })
	for _, tt := range tests {
		for _, room := range []int{tt.need, tt.need - 1} {
			maxHeadersPerGet = int64(room)
			args := map[string]any{"ids": []string{f.id(tt.msg)}}
			for k, v := range tt.args {
				args[k] = v
			}
			name, out := f.call("Email/get", args)
			switch {
			case room == tt.need && name != "Email/get":
				t.Errorf("%s: with room for %d bytes: %v", tt.name, room, out)
			case room < tt.need && errorType(name, out) != "requestTooLarge":
				t.Errorf("%s: with room for %d bytes, %d short: %s %v", tt.name, room, tt.need-room, name, out)
			}
		}
	}
}

// searches counts the searches the mail server has been asked for.
func (f *fixture) searches() int {
	n := 0
	for _, c := range f.imap.Commands() {
		if c == "UID SEARCH" {
			n++
		}
	}
	return n
}

// A condition this server does not know is refused, wherever it stands in
// the filter, rather than left out so that the filter matches more.
func TestEmailQueryRefusesConditionsItDoesNotKnow(t *testing.T) {
	f := newFixture(t)
	inbox := f.mailbox("INBOX")
	for _, filter := range []map[string]any{
		{"notInMailbox": inbox},
		{"inMailbox": inbox, "subjectLike": "café"},
		{"operator": "OR", "conditions": []any{map[string]any{"inMailbox": inbox}, map[string]any{"isUnread": true}}},
	} {
		if name, out := f.call("Email/query", map[string]any{"filter": filter}); errorType(name, out) != "unsupportedFilter" {
			t.Errorf("%s: %s %v", asJSON(filter), name, out)
		}
	}
	// Every condition of RFC 8621 but hasAttachment is known.
	known := map[string]any{
		"inMailbox": inbox, "inMailboxOtherThan": []string{}, "before": "2030-01-01T00:00:00Z", "after": "2020-01-01T00:00:00Z",
		"minSize": 1, "maxSize": 1 << 30, "allInThreadHaveKeyword": "$seen", "someInThreadHaveKeyword": "$seen",
		"noneInThreadHaveKeyword": "$flagged", "hasKeyword": "$seen", "notKeyword": "$flagged", "text": "café",
		"from": "alice", "to": "user", "cc": "carol", "bcc": "", "subject": "café", "body": "meet", "header": []string{"X-Mailer"},
	}
	for name, value := range known {
		if got, out := f.call("Email/query", map[string]any{"filter": map[string]any{name: value}}); got != "Email/query" {
			t.Errorf("%s: %s %v", name, got, out)
		}
	}
}

// Each condition the index cannot check is a search of every folder on the
// mail server, so a filter may hold only so many.
func TestAFilterAsksTheServerSoOftenAndNoMore(t *testing.T) {
	f := newFixture(t)
	texts := func(n int) map[string]any {
		var c []any
		for i := range n {
			c = append(c, map[string]any{"text": fmt.Sprintf("word%d", i)})
		}
		return map[string]any{"operator": "OR", "conditions": c}
	}
	before := f.searches()
	if name, out := f.call("Email/query", map[string]any{"filter": texts(maxFilterSearches)}); name != "Email/query" {
		t.Fatalf("%d searches: %s %v", maxFilterSearches, name, out)
	}
	folders := (f.searches() - before) / maxFilterSearches
	if folders < 2 {
		t.Fatalf("%d searches for %d conditions", f.searches()-before, maxFilterSearches)
	}

	before = f.searches()
	if name, out := f.call("Email/query", map[string]any{"filter": texts(maxFilterSearches + 1)}); errorType(name, out) != "unsupportedFilter" {
		t.Errorf("%d searches: %s %v", maxFilterSearches+1, name, out)
	}
	if got := f.searches() - before; got != 0 {
		t.Errorf("the server was asked %d times before the filter was refused", got)
	}

	// Conditions the index checks cost the server nothing and are not
	// counted.
	var c []any
	for range 4 * maxFilterSearches {
		c = append(c, map[string]any{"hasKeyword": "$seen"})
	}
	if name, out := f.call("Email/query", map[string]any{"filter": map[string]any{"operator": "OR", "conditions": c}}); name != "Email/query" {
		t.Errorf("%d conditions of the index: %s %v", len(c), name, out)
	}
}

// A text part longer than what is fetched of it comes back cut short at a
// character, and not marked as damaged for it. A limit on the value however
// large asks for no more than the whole part.
func TestALongTextPartCutShortIsNotDamaged(t *testing.T) {
	f := newFixture(t)
	// An odd number of ASCII bytes and then two-byte characters, so that a
	// cut at an even number of bytes falls within a character.
	body := "a" + strings.Repeat("é", 3000)
	msg := "From: Alice Example <alice@example.org>\r\n" +
		"To: user@example.org\r\n" +
		"Subject: Long\r\n" +
		"Message-ID: <long@example.org>\r\n" +
		"Date: Sat, 7 Nov 2026 09:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" + body
	f.uids["long"] = f.imap.DeliverAt("INBOX", msg, time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC))
	f.sweep()
	value := func(max int) map[string]any {
		t.Helper()
		got := f.get(f.id("long"), map[string]any{"properties": []string{"bodyValues"}, "fetchTextBodyValues": true, "maxBodyValueBytes": max})
		return got["bodyValues"].(map[string]any)["1"].(map[string]any)
	}
	// Four times the limit and a little more is fetched: an even number.
	v := value(1)
	if v["value"] != "a" || v["isTruncated"] != true || v["isEncodingProblem"] != false {
		t.Errorf("cut short: %v", v)
	}
	v = value(math.MaxInt64 / 2)
	if v["value"] != body || v["isTruncated"] != false || v["isEncodingProblem"] != false {
		t.Errorf("with a limit past any part: %.40v", v)
	}
}

// A filter may hold only so many operators and conditions, those the index
// checks as well, and the index can answer the largest allowed, however
// much each condition asks.
func TestAFilterHoldsSoManyConditionsAndNoMore(t *testing.T) {
	f := newFixture(t)
	inbox := f.mailbox("INBOX")
	heavy := map[string]any{
		"inMailbox": inbox, "inMailboxOtherThan": []string{f.mailbox("Sent")},
		"before": "2030-01-01T00:00:00Z", "after": "2020-01-01T00:00:00Z", "minSize": 1, "maxSize": 1 << 30,
		"allInThreadHaveKeyword": "$seen", "someInThreadHaveKeyword": "$seen", "noneInThreadHaveKeyword": "$flagged",
		"hasKeyword": "$seen", "notKeyword": "$flagged",
	}
	or := func(n int, c any) map[string]any {
		return map[string]any{"operator": "OR", "conditions": slices.Repeat([]any{c}, n)}
	}
	// One operator and the conditions under it.
	if name, out := f.call("Email/query", map[string]any{"filter": or(maxFilterNodes-1, heavy)}); name != "Email/query" {
		t.Errorf("%d nodes: %s %v", maxFilterNodes, name, out)
	}
	for what, filter := range map[string]any{
		"conditions":       or(maxFilterNodes, heavy),
		"empty operators":  or(maxFilterNodes, map[string]any{"operator": "AND", "conditions": []any{}}),
		"many conditions":  or(2000, map[string]any{"hasKeyword": "$seen"}),
		"nested operators": nested(maxFilterDepth, or(maxFilterNodes-maxFilterDepth, nil)),
	} {
		if name, out := f.call("Email/query", map[string]any{"filter": filter}); errorType(name, out) != "unsupportedFilter" {
			t.Errorf("%s past the limit: %s %v", what, name, out)
		}
	}
}

// Properties asked for are each looked up once, so a long list costs in
// proportion to its length: a client may ask for any number of header
// properties.
func BenchmarkProperties(b *testing.B) {
	for _, n := range []int{1000, 10000, 100000} {
		asked := make([]string, n)
		for i := range asked {
			asked[i] = fmt.Sprintf("header:X-Field-%d", i)
		}
		isHeader := func(p string) bool { _, ok := parseHeaderProperty(p); return ok }
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				if _, err := properties(&asked, emailProperties, isHeader, "id"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Properties come back once each, in the order asked, with the one always
// returned first, and an unknown one is refused.
func TestPropertiesAreEachListedOnce(t *testing.T) {
	asked := []string{"subject", "header:X-A", "id", "subject", "header:x-a", "header:X-A"}
	isHeader := func(p string) bool { _, ok := parseHeaderProperty(p); return ok }
	got, err := properties(&asked, emailProperties, isHeader, "id")
	if want := []string{"id", "subject", "header:X-A", "header:x-a"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}
	if _, err := properties(&[]string{"subject", "colour"}, emailProperties, isHeader, "id"); err == nil {
		t.Error("an unknown property was taken")
	}
}
