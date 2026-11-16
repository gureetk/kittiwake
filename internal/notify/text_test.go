package notify

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClean(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{"plain text", "Lunch on Friday?", 50, "Lunch on Friday?"},
		{"nothing", "", 50, ""},
		{"only white space", " \t\r\n ", 50, ""},
		{"white space around and within", "  Lunch \t on\r\n  Friday  ", 50, "Lunch on Friday"},
		{"more than one line", "First line\nSecond line\r\n\r\nThird", 50, "First line Second line Third"},
		{"control characters", "A\x00B\x07C\x1bD\x7fE\u0085F", 50, "A B C D E F"},
		{"other kinds of space", "A\u00a0B\u2003C\u2028D\u2029E\u3000F", 50, "A B C D E F"},
		{"text in other scripts", "Grüße aus Zürich, 東京 and Αθήνα", 50, "Grüße aus Zürich, 東京 and Αθήνα"},
		{"emoji made of several characters", "Family 👨\u200d👩\u200d👧 and flag 🇨🇦 ❤\ufe0f", 50, "Family 👨\u200d👩\u200d👧 and flag 🇨🇦 ❤\ufe0f"},
		{"right-to-left text keeps its marks", "שלום\u200f!", 50, "שלום\u200f!"},
		{"an override that reverses the text", "invoice\u202egpj.exe", 50, "invoicegpj.exe"},
		{"every direction control", "a\u202ab\u202bc\u202cd\u202de\u202ef\u2066g\u2067h\u2068i\u2069j", 50, "abcdefghij"},
		{"a byte order mark", "\ufeffHello", 50, "Hello"},
		{"bytes that are not text", "caf\xe9 \xff\xfe ok", 50, "caf\ufffd \ufffd\ufffd ok"},
		{"exactly at the limit", "abcdefghij", 10, "abcdefghij"},
		{"one over the limit", "abcdefghijk", 10, "abcdefghi…"},
		{"cut after a space", "abcdefgh ijk", 10, "abcdefgh…"},
		{"cut before a space", "abcdefghi jk", 10, "abcdefghi…"},
		{"white space at the limit", "abcdefghij   ", 10, "abcdefghij"},
		{"cut counts characters, not bytes", "ééééééééééé", 10, "ééééééééé…"},
	}
	for _, tt := range tests {
		got := clean(tt.in, tt.limit)
		if got != tt.want {
			t.Errorf("%s: clean(%q, %d) = %q, want %q", tt.name, tt.in, tt.limit, got, tt.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: the result %q is not valid text", tt.name, got)
		}
		if n := utf8.RuneCountInString(got); n > tt.limit {
			t.Errorf("%s: the result has %d characters, more than the limit of %d", tt.name, n, tt.limit)
		}
	}
}

func TestCleanBoundsItsWork(t *testing.T) {
	// A subject can be as long as a mail server lets a header be. However
	// long, what comes out fits a notification, and fits ntfy's limit of
	// 1024 bytes for a title with room to spare.
	for _, in := range []string{
		strings.Repeat("x", 1<<20),
		strings.Repeat("x ", 1<<19),
		strings.Repeat("\U0001f600", 1<<18),
		strings.Repeat(" \t\n", 1<<18) + "end",
	} {
		for _, limit := range []int{maxTitle, maxText} {
			got := clean(in, limit)
			if n := utf8.RuneCountInString(got); n > limit {
				t.Errorf("the result has %d characters, more than the limit of %d", n, limit)
			}
			if limit == maxTitle && len(got) > 1024 {
				t.Errorf("a title of %d bytes is more than ntfy takes", len(got))
			}
		}
	}
	if got := clean(strings.Repeat(" \t\n", 1<<18)+"end", maxText); got != "end" {
		t.Errorf("got %q, want the text that follows the white space", got)
	}
}

func TestCountText(t *testing.T) {
	for n, want := range map[int]string{1: "1 new message", 2: "2 new messages", 10000: "10000 new messages"} {
		if got := countText(n); got != want {
			t.Errorf("countText(%d) = %q, want %q", n, got, want)
		}
	}
}
