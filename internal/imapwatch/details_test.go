package imapwatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/charset"
	"github.com/gureetk/kittiwake/internal/imaptest"
)

// These tests cover what a watcher reads of a message when Options.Details
// asks it to.

// mail returns a message with the given From and Subject lines.
func mail(from, subject string) string {
	return "From: " + from + "\r\n" +
		"To: User <user@example.org>\r\n" +
		"Subject: " + subject + "\r\n" +
		"\r\n" +
		"The text of a message is never read.\r\n"
}

// describing sets up a watcher that describes up to limit messages at once.
func describing(t *testing.T, srv server, limit int) *run {
	t.Helper()
	r := prepare(t, srv)
	r.opts.Details = limit
	r.start(nil)
	return r
}

// next waits for the next report of new mail.
func (r *run) next() Event {
	r.t.Helper()
	select {
	case e := <-r.events:
		return e
	case <-time.After(patience):
		r.t.Fatal("no new mail was reported")
		return Event{}
	}
}

// show spells out messages for a failure report. Printing them the usual
// way gives their UIDs alone.
func show(messages []Message) string {
	if len(messages) == 0 {
		return " none"
	}
	var b strings.Builder
	for _, m := range messages {
		fmt.Fprintf(&b, "\n\tUID %d from %q <%s> about %q", m.UID, m.FromName, m.FromAddress, m.Subject)
	}
	return b.String()
}

func expectMessages(t *testing.T, got, want []Message) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got messages:%s\nwant:%s", show(got), show(want))
	}
}

func TestSaysWhoNewMailIsFromWhenAsked(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := describing(t, srv, 5)
	idling(t, srv, 1)

	uid := srv.DeliverMessage("INBOX", mail("Alice Example <alice@example.org>", "Lunch on Friday?"))
	e := r.next()
	if !reflect.DeepEqual(e.UIDs, []uint32{uid}) {
		t.Errorf("got UIDs %v, want %d", e.UIDs, uid)
	}
	expectMessages(t, e.Messages, []Message{
		{UID: uid, FromName: "Alice Example", FromAddress: "alice@example.org", Subject: "Lunch on Friday?"},
	})

	// Text outside ASCII, a sender without a name, and a message with
	// neither sender nor subject.
	second := srv.DeliverMessage("INBOX", mail("=?utf-8?q?Zo=C3=AB_M=C3=BCller?= <zoe@example.org>", "=?utf-8?b?R3LDvMOfZSBhdXMgWsO8cmljaCDwn5GL?="))
	expectMessages(t, r.next().Messages, []Message{
		{UID: second, FromName: "Zoë Müller", FromAddress: "zoe@example.org", Subject: "Grüße aus Zürich 👋"},
	})
	third := srv.DeliverMessage("INBOX", mail("bob@example.org", "Invoice 42"))
	expectMessages(t, r.next().Messages, []Message{
		{UID: third, FromAddress: "bob@example.org", Subject: "Invoice 42"},
	})
	fourth := srv.DeliverMessage("INBOX", "To: User <user@example.org>\r\n\r\nNothing to go by.\r\n")
	expectMessages(t, r.next().Messages, []Message{{UID: fourth}})

	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections, want everything to happen on the first", n)
	}
}

func TestDescribesMailThatArrivesTogether(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := describing(t, srv, 3)
	idling(t, srv, 1)

	release := srv.Hold()
	srv.DropConnections()
	var want []Message
	for _, name := range []string{"Alice", "Bob", "Carol"} {
		uid := srv.DeliverMessage("INBOX", mail(name+" <"+strings.ToLower(name)+"@example.org>", "From "+name))
		want = append(want, Message{UID: uid, FromName: name, FromAddress: strings.ToLower(name) + "@example.org", Subject: "From " + name})
	}
	release()

	e := r.next()
	if len(e.UIDs) != 3 {
		t.Fatalf("got UIDs %v, want three in one report", e.UIDs)
	}
	expectMessages(t, e.Messages, want)
	if n := srv.DetailRequests(); n != 1 {
		t.Errorf("the server was asked %d times, want once for all three", n)
	}
}

func TestReadsNothingOfAMessageUnlessAsked(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := watch(t, srv, nil)
	idling(t, srv, 1)

	srv.Deliver("INBOX")
	if e := r.next(); e.Messages != nil {
		t.Errorf("got messages:%s\nwant none without Details", show(e.Messages))
	}
	idling(t, srv, 2)
	if n := srv.DetailRequests(); n != 0 {
		t.Errorf("the server was asked about messages %d times, want never", n)
	}
}

func TestDoesNotDescribeMoreMailThanAsked(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := describing(t, srv, 2)
	idling(t, srv, 1)

	release := srv.Hold()
	srv.DropConnections()
	for range 3 {
		srv.Deliver("INBOX")
	}
	release()

	e := r.next()
	if len(e.UIDs) != 3 || e.Messages != nil {
		t.Errorf("got UIDs %v and messages:%s\nwant three UIDs and no messages", e.UIDs, show(e.Messages))
	}
	if n := srv.DetailRequests(); n != 0 {
		t.Errorf("the server was asked about messages %d times, want never", n)
	}

	// A smaller batch afterwards is described again.
	uid := srv.Deliver("INBOX")
	expectMessages(t, r.next().Messages, []Message{
		{UID: uid, FromName: "Sender", FromAddress: "sender@example.org", Subject: "Test message"},
	})
}

func TestReportsMailTheServerWillNotDescribe(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := describing(t, srv, 5)
	idling(t, srv, 1)

	srv.RefuseDetails(true)
	uid := srv.Deliver("INBOX")
	e := r.next()
	if !reflect.DeepEqual(e.UIDs, []uint32{uid}) || len(e.Messages) != 0 {
		t.Errorf("got UIDs %v and messages:%s\nwant UID %d and no messages", e.UIDs, show(e.Messages), uid)
	}
	r.logged("would not say who new mail is from")

	// The refusal costs nothing else: the connection stays, and the server
	// is asked again for the next message.
	srv.RefuseDetails(false)
	uid = srv.Deliver("INBOX")
	expectMessages(t, r.next().Messages, []Message{
		{UID: uid, FromName: "Sender", FromAddress: "sender@example.org", Subject: "Test message"},
	})
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections, want the refusal to leave the first in place", n)
	}
}

// If describing a message is what breaks the connection, doing it again
// after reconnecting would break the next connection too, and so on without
// end. The mail must get reported all the same.
func TestGivesUpDescribingMailThatBreaksTheConnection(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := describing(t, srv, 5)
	idling(t, srv, 1)

	srv.DropOnDetails(true)
	uid := srv.Deliver("INBOX")
	e := r.next()
	if !reflect.DeepEqual(e.UIDs, []uint32{uid}) || len(e.Messages) != 0 {
		t.Errorf("got UIDs %v and messages:%s\nwant UID %d and no messages", e.UIDs, show(e.Messages), uid)
	}
	if c, d := srv.Connections(), srv.DetailRequests(); c != 2 || d != 1 {
		t.Errorf("%d connections and %d requests for details, want 2 and 1", c, d)
	}
	r.quiet(50 * time.Millisecond)

	// Later mail gets a try of its own.
	srv.DropOnDetails(false)
	uid = srv.Deliver("INBOX")
	expectMessages(t, r.next().Messages, []Message{
		{UID: uid, FromName: "Sender", FromAddress: "sender@example.org", Subject: "Test message"},
	})
}

// With Details the watcher sends one more kind of command, and it must be as
// harmless as the others: it asks for the envelope and nothing else.
func TestDescribingIsReadOnly(t *testing.T) {
	srv := imaptest.NewServer(t)
	r := describing(t, srv, 5)
	idling(t, srv, 1)
	srv.Deliver("INBOX")
	r.next()
	idling(t, srv, 2)
	srv.DropConnections()
	idling(t, srv, 3)
	srv.Deliver("INBOX")
	r.next()
	r.stop()

	allowed := []string{"CAPABILITY", "AUTHENTICATE", "LOGIN", "EXAMINE", "UID SEARCH", "UID FETCH", "IDLE", "LOGOUT"}
	commands := srv.Commands()
	for _, name := range commands {
		if !slices.Contains(allowed, name) {
			t.Errorf("the watcher sent %s", name)
		}
	}
	if !slices.Contains(commands, "EXAMINE") {
		t.Errorf("no EXAMINE among the commands sent: %v", commands)
	}

	requests := fetchRE.FindAllStringSubmatch(srv.Transcript(), -1)
	if len(requests) != 2 {
		t.Errorf("%d requests for details in the transcript, want 2", len(requests))
	}
	for _, request := range requests {
		if request[1] != "(UID ENVELOPE)" {
			t.Errorf("the watcher asked for %s, want (UID ENVELOPE)", request[1])
		}
	}
}

// fetchRE matches a request for details and captures what it asks for.
var fetchRE = regexp.MustCompile(`(?m)^T[0-9]+ UID FETCH \S+ (.*?)\r?$`)

// envelope writes a server's description of a message. Each argument is
// written as it is, so a string needs its quotes and NIL stands for nothing.
func envelope(seq int, uid uint32, subject, from string) string {
	return fmt.Sprintf(`* %d FETCH (UID %d ENVELOPE (NIL %s %s NIL NIL NIL NIL NIL NIL NIL))`, seq, uid, subject, from)
}

// describingScript runs a watcher against a server whose inbox receives
// count messages at once, with UIDs from 1 up, and which answers the
// question about them with the given replies. It does the same on every
// connection.
func describingScript(t *testing.T, count int, replies ...string) *run {
	t.Helper()
	found := "* SEARCH"
	for uid := 1; uid <= count; uid++ {
		found += fmt.Sprintf(" %d", uid)
	}
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		idled := false
		c.Send(greeting)
		c.Serve(func(name, args string) []string {
			switch name {
			case "LOGIN":
				return []string{loggedIn}
			case "EXAMINE":
				return folderOf(0)
			case "UID SEARCH":
				if !idled {
					return []string{"* SEARCH", "{tag} OK done"}
				}
				return []string{found, "{tag} OK done"}
			case "UID FETCH":
				return append(slices.Clone(replies), "{tag} OK done")
			case "IDLE":
				if !idled {
					idled = true
					return []string{"+ idling", fmt.Sprintf("* %d EXISTS", count)}
				}
			}
			return nil
		})
	})
	return describing(t, srv, 100)
}

func TestReadsNamesAndSubjectsAsServersSendThem(t *testing.T) {
	alice := `(("Alice" NIL "alice" "example.org"))`
	tests := []struct {
		name          string
		subject, from string // as the server sends them
		want          Message
	}{
		{
			name:    "plain text",
			subject: `"Hello"`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org", Subject: "Hello"},
		},
		{
			name:    "UTF-8 in base64",
			subject: `"=?UTF-8?B?U23DuHJyZWJyw7hk?="`, from: `(("=?UTF-8?B?QmrDuHJu?=" NIL "bjorn" "example.org"))`,
			want: Message{FromName: "Bjørn", FromAddress: "bjorn@example.org", Subject: "Smørrebrød"},
		},
		{
			name:    "UTF-8 with a language",
			subject: `"=?utf-8*en?q?Caf=C3=A9?="`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org", Subject: "Café"},
		},
		{
			name:    "ISO-8859-1",
			subject: `"=?iso-8859-1?q?Pi=F1ata_f=FCr_alle?="`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org", Subject: "Piñata für alle"},
		},
		{
			name:    "Windows-1252",
			subject: `"=?windows-1252?Q?=93Caf=E9=94_=96_5_=80?="`, from: `(("=?Windows-1252?Q?Zo=EB_O=92Neil?=" NIL "zoe" "example.org"))`,
			want: Message{FromName: "Zoë O’Neil", FromAddress: "zoe@example.org", Subject: "“Café” – 5 €"},
		},
		{
			name:    "ISO-8859-15",
			subject: `"=?ISO-8859-15?Q?5_=A4_pour_un_c=BDur?="`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org", Subject: "5 € pour un cœur"},
		},
		{
			name:    "a subject in several pieces",
			subject: `"Re: =?utf-8?q?Gr=C3=BC=C3=9Fe?= =?utf-8?q?_aus?= Bern"`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org", Subject: "Re: Grüße aus Bern"},
		},
		{
			name:    "text sent as a block of bytes",
			subject: "{12}\r\nSaid \"hello\"", from: "((\"Sm\\\\ith, \\\"Al\\\"\" NIL \"al\" \"example.org\"))",
			want: Message{FromName: `Sm\ith, "Al"`, FromAddress: "al@example.org", Subject: `Said "hello"`},
		},
		{
			name:    "character sets beyond the western ones",
			subject: `"=?gb2312?B?xOO6ww==?="`, from: `(("=?shift_jis?B?k/qWe4zq?=" NIL "taro" "example.org"))`,
			want: Message{FromName: "日本語", FromAddress: "taro@example.org", Subject: "你好"},
		},
		{
			name:    "a character set that cannot be read",
			subject: `"=?x-unheard-of?B?xOO6ww==?="`, from: `(("=?x-unheard-of?B?k/qWe4zq?=" NIL "taro" "example.org"))`,
			want: Message{FromAddress: "taro@example.org"},
		},
		{
			name:    "one piece of several that cannot be read",
			subject: `"Re: =?utf-8?q?Gr=C3=BC=C3=9Fe?= =?x-unheard-of?B?8NLJ18XU?="`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org"},
		},
		{
			name:    "a piece that is damaged",
			subject: `"=?utf-8?B?!!!not-base64!!!?="`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org"},
		},
		{
			name:    "no subject and no name",
			subject: `NIL`, from: `((NIL NIL "bob" "example.org"))`,
			want: Message{FromAddress: "bob@example.org"},
		},
		{
			name:    "an empty subject",
			subject: `""`, from: alice,
			want: Message{FromName: "Alice", FromAddress: "alice@example.org"},
		},
		{
			name:    "no sender",
			subject: `"Hello"`, from: `NIL`,
			want: Message{Subject: "Hello"},
		},
		{
			name:    "several senders",
			subject: `"Hello"`, from: `(("Carol" NIL "carol" "example.org") ("Dave" NIL "dave" "example.org"))`,
			want: Message{FromName: "Carol", FromAddress: "carol@example.org", Subject: "Hello"},
		},
		{
			name:    "a named group of senders",
			subject: `"Hello"`, from: `((NIL NIL "Team" NIL) ("Erin" NIL "erin" "example.org") (NIL NIL NIL NIL))`,
			want: Message{FromName: "Erin", FromAddress: "erin@example.org", Subject: "Hello"},
		},
		{
			name:    "a sender the server could not make sense of",
			subject: `"Hello"`, from: `((NIL NIL "=?gb2312?B?xOO6ww==?=" "MISSING_DOMAIN"))`,
			want: Message{Subject: "Hello"},
		},
	}

	var replies []string
	var want []Message
	for i, tt := range tests {
		uid := uint32(i + 1)
		replies = append(replies, envelope(i+1, uid, tt.subject, tt.from))
		tt.want.UID = uid
		want = append(want, tt.want)
	}
	got := describingScript(t, len(tests), replies...).next().Messages
	if len(got) != len(want) {
		t.Fatalf("got messages:%s\nwant %d of them", show(got), len(want))
	}
	for i, tt := range tests {
		if got[i] != want[i] {
			t.Errorf("%s:\ngot: %s\nwant:%s", tt.name, show(got[i:i+1]), show(want[i:i+1]))
		}
	}
}

func TestCopesWithOddAnswersAboutMessages(t *testing.T) {
	// Three messages arrive. The server describes the third before the
	// second, says nothing useful about the first, which another program may
	// have deleted in the meantime, and adds an answer nobody asked for.
	e := describingScript(t, 3,
		`* 3 FETCH (UID 3 ENVELOPE (NIL "Third" (("C" NIL "c" "example.org")) NIL NIL NIL NIL NIL NIL NIL))`,
		`* 1 FETCH (UID 1 FLAGS (\Seen))`,
		`* 9 FETCH (UID 9 ENVELOPE (NIL "Not asked for" (("X" NIL "x" "example.org")) NIL NIL NIL NIL NIL NIL NIL))`,
		`* 2 FETCH (ENVELOPE (NIL "Second" (("B" NIL "b" "example.org")) NIL NIL NIL NIL NIL NIL NIL) UID 2)`,
	).next()
	if !reflect.DeepEqual(e.UIDs, []uint32{1, 2, 3}) {
		t.Errorf("got UIDs %v, want 1 2 3", e.UIDs)
	}
	expectMessages(t, e.Messages, []Message{
		{UID: 2, FromName: "B", FromAddress: "b@example.org", Subject: "Second"},
		{UID: 3, FromName: "C", FromAddress: "c@example.org", Subject: "Third"},
	})
}

// An answer about a message that cannot be made sense of ends the
// connection, and the client library's account of it can quote a piece of
// the answer. That piece is mail content, so the account must stay out of
// the log, and the mail must be reported regardless.
func TestKeepsAnAnswerItCannotReadOutOfTheLog(t *testing.T) {
	answers := []string{
		`* 1 FETCH (UID 1 ENVELOPE (NIL "Budget" (("Alice" NIL "alice" "example.org")) NIL NIL NIL NIL NIL NIL NIL) S3cretWord "x")`,
		`* 1 FETCH (UID 1 ENVELOPE (NIL "Budget" S3cretWord))`,
		`* 1 FETCH (UID 1 ENVELOPE (NIL "Budget" (("Alice" NIL "alice" "example.org")) NIL NIL NIL NIL NIL NIL NIL))` + "\r\n* S3cretWord",
		`* 1 FETCH (UID 1 ENVELOPE (NIL "Budget" ((S3cretWord`,
	}
	for _, answer := range answers {
		r := describingScript(t, 1, answer)
		e := r.next()
		if !reflect.DeepEqual(e.UIDs, []uint32{1}) || len(e.Messages) != 0 {
			t.Errorf("after %s:\ngot UIDs %v and messages:%s\nwant UID 1 and no messages", answer, e.UIDs, show(e.Messages))
		}
		r.stop()

		logs := r.logs.String()
		if !strings.Contains(logs, "the connection failed while reading who new mail is from") {
			t.Errorf("after %s:\nthe log does not say what failed:\n%s", answer, logs)
		}
		for _, private := range []string{"s3cretword", "budget", "alice"} {
			if strings.Contains(strings.ToLower(logs), private) {
				t.Errorf("after %s:\nthe log contains %q:\n%s", answer, private, logs)
			}
		}
	}
}

func TestCharsetReader(t *testing.T) {
	tests := []struct {
		charset string
		input   string
		want    string
	}{
		{"utf-8", "na\xc3\xafve", "naïve"},
		{"UTF8", "na\xc3\xafve", "naïve"},
		{"us-ascii", "plain", "plain"},
		{"latin1", "na\xefve", "naïve"},
		{"ISO_8859-1", "\xa4", "¤"},
		{"windows-1252", "\x80\x85\x99 na\xefve", "€…™ naïve"},
		{"CP1252", "\x8a\x9a\x9f", "ŠšŸ"},
		{"windows-1252", "\x81", "\ufffd"},
		{"gb2312", "\xc4\xe3\xba\xc3", "你好"},
		{"Shift_JIS", "\x82\xa0", "あ"},
		{"koi8-r", "\xf0\xd2\xc9", "При"},
		{"iso-8859-2", "\xb1", "ą"},
		{"windows-1251", "\xcf", "П"},
		{"iso-8859-15", "\xa4\xa6\xa8\xb4\xb8\xbc\xbd\xbe na\xefve", "€ŠšŽžŒœŸ naïve"},
		{"Latin9", "\xa4", "€"},
		{"iso-8859-15*fr", "\xbd", "œ"},
	}
	for _, tt := range tests {
		r, err := charset.Reader(tt.charset, strings.NewReader(tt.input))
		if err != nil {
			t.Errorf("%s: %v", tt.charset, err)
			continue
		}
		got, err := io.ReadAll(r)
		if err != nil || string(got) != tt.want {
			t.Errorf("%s: got %q, %v, want %q", tt.charset, got, err, tt.want)
		}
	}

	for _, name := range []string{"utf-7", "", "x", "nonsense-charset"} {
		if _, err := charset.Reader(name, strings.NewReader("abc")); err == nil {
			t.Errorf("%q: accepted, want it reported as unsupported", name)
		}
	}
}

func TestReadable(t *testing.T) {
	for _, s := range []string{"", "Hello", "1 + 1 =? 2", "=?", "a =?b?= c", "What does =?utf-8? mean", "5 € =? 5 EUR ?="} {
		if got := readable(s); got != s {
			t.Errorf("readable(%q) = %q, want it unchanged", s, got)
		}
	}
	for _, s := range []string{"=?gb2312?B?xOO6ww==?=", "Re: =?koi8-r?q?=F0?= and more", "=?x?Q??=", "=?utf-8?b?!!!?="} {
		if got := readable(s); got != "" {
			t.Errorf("readable(%q) = %q, want nothing", s, got)
		}
	}
}

// What is read of a message is mail content. It must not leak into a log
// through an event or a message that gets printed or logged whole.
func TestMessagesKeepTheirContentToThemselves(t *testing.T) {
	m := Message{UID: 7, FromName: "Alice Example", FromAddress: "alice@example.org", Subject: "Lunch on Friday?"}
	e := Event{Kind: NewMail, Account: "test", Folder: "INBOX", UIDValidity: 3, UIDs: []uint32{7}, Messages: []Message{m}}

	var logs bytes.Buffer
	for _, handler := range []slog.Handler{
		slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
		slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
	} {
		logger := slog.New(handler)
		logger.Info("message", "message", m, "pointer", &m)
		logger.Info("event", "event", e, "messages", e.Messages)
		logger.Info("grouped", slog.Group("mail", slog.Any("message", m)))
	}

	outputs := map[string]string{"the log": logs.String()}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		outputs[verb] = fmt.Sprintf(verb+" "+verb+" "+verb+" "+verb, m, &m, e, []Message{m})
	}
	outputs["an error"] = fmt.Errorf("handling %v: %w", m, fmt.Errorf("event %v", e)).Error()
	outputs["Sprint"] = fmt.Sprint(m, e) + fmt.Sprintln(&m, &e)
	asJSON, err := json.Marshal([]any{m, &m, e, map[string][]Message{"messages": {m}}})
	if err != nil {
		t.Fatal(err)
	}
	outputs["JSON"] = string(asJSON)

	for where, output := range outputs {
		for _, private := range []string{"Alice", "alice", "example.org", "Lunch", "Friday"} {
			if strings.Contains(output, private) {
				t.Errorf("%s shows %q: %s", where, private, output)
			}
		}
		if !strings.Contains(output, "7") {
			t.Errorf("%s does not show the UID: %s", where, output)
		}
	}
}
