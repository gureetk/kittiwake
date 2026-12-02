package mailsync

import (
	"slices"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/store"
)

func TestFields(t *testing.T) {
	raw := "Subject: a long\r\n subject\r\n\tfolded twice\r\n" +
		"not a field\r\n" +
		"X Bad Name: skipped\r\n" +
		"References: <1@x>\r\n  <2@x> <2@x>\r\n" +
		"In-Reply-To: <3@x> (a comment)\r\n" +
		"Message-ID:<own@x>\r\n" +
		"Date: Tue, 3 Nov 2026 10:00:00 +0100\r\n" +
		"Received: one\r\nReceived: two\r\n" +
		"\r\n"
	f := fields([]byte(raw))
	if got := f["subject"]; !slices.Equal(got, []string{"a long subject folded twice"}) {
		t.Errorf("subject %q", got)
	}
	if got := f["received"]; !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("received %q", got)
	}
	if _, ok := f["x bad name"]; ok {
		t.Error("a name with spaces was read as a field")
	}
	if got := ownID(f); got != "<own@x>" {
		t.Errorf("own id %q", got)
	}
	if got := references(f); !slices.Equal(got, []string{"<1@x>", "<2@x>", "<3@x>"}) {
		t.Errorf("references %q", got)
	}
	if got, want := sentAt(f), time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("sent %s", got)
	}
}

func TestMessageIDsInOddForms(t *testing.T) {
	tests := []struct {
		raw, own string
	}{
		{"Message-ID: <a@x>\r\n", "<a@x>"},
		{"Message-Id: bare@x\r\n", "<bare@x>"},
		{"Message-ID: two words\r\n", ""},
		{"Message-ID: <>\r\n", ""},
		{"Message-ID: <unclosed@x\r\n", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := ownID(fields([]byte(tt.raw))); got != tt.own {
			t.Errorf("%q: own id %q, want %q", tt.raw, got, tt.own)
		}
	}
	if got := sentAt(fields([]byte("Date: yesterday\r\n"))); !got.IsZero() {
		t.Errorf("an unreadable date gave %s", got)
	}
}

func TestFlags(t *testing.T) {
	system, keywords, deleted := flags([]string{`\Seen`, `\ANSWERED`, `\Recent`, "$Forwarded", "Work", "bad(", `\Draft`})
	if system != store.FlagSeen|store.FlagAnswered|store.FlagDraft || deleted {
		t.Errorf("system %b, deleted %v", system, deleted)
	}
	if !slices.Equal(keywords, []string{"$forwarded", "work"}) {
		t.Errorf("keywords %q", keywords)
	}
	// The index keeps keywords sorted and once each.
	if _, keywords, _ := flags([]string{"Work", "$alpha", "work", "$Seen"}); !slices.Equal(keywords, []string{"$alpha", "work"}) {
		t.Errorf("keywords %q, want them sorted and once each", keywords)
	}
	if _, _, deleted := flags([]string{`\Deleted`}); !deleted {
		t.Error(`\Deleted not noticed`)
	}
	if _, keywords, _ := flags(nil); keywords == nil {
		t.Error("no keywords should be an empty list, not nil")
	}
}

func TestRoles(t *testing.T) {
	folders := []imapread.Folder{
		{Name: "INBOX", Delimiter: ".", Selectable: true},
		{Name: "INBOX.Sent", Delimiter: ".", Selectable: true},
		{Name: "Sent Items", Delimiter: ".", Selectable: true, SpecialUse: `\Sent`},
		{Name: "INBOX.Trash", Delimiter: ".", Selectable: true},
		{Name: "Spam", Delimiter: ".", Selectable: true},
		{Name: "Junk", Delimiter: ".", Selectable: true},
		{Name: "Old.Drafts", Delimiter: ".", Selectable: true},
		{Name: "Archive", Delimiter: ".", Selectable: false},
		{Name: "Everything", Delimiter: ".", Selectable: true, SpecialUse: `\All`},
	}
	want := map[string]string{
		"INBOX":       "inbox",
		"INBOX.Sent":  "",     // the special-use folder has the role
		"Sent Items":  "sent", // from its attribute
		"INBOX.Trash": "trash",
		"Spam":        "junk",
		"Junk":        "", // taken by the first
		"Old.Drafts":  "", // too deep to be the usual one
		"Archive":     "", // holds no mail
		"Everything":  "all",
	}
	for _, info := range folderInfos(folders) {
		if info.Role != want[info.Name] {
			t.Errorf("%s: role %q, want %q", info.Name, info.Role, want[info.Name])
		}
	}
}
