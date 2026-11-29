package charset

import (
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDecode(t *testing.T) {
	tests := []struct {
		charset, in, want string
		problem           bool
	}{
		{"utf-8", "na\xc3\xafve", "naïve", false},
		{"UTF8", "na\xc3\xafve", "naïve", false},
		{"utf-8*en", "x", "x", false},
		{"us-ascii", "plain", "plain", false},
		{"us-ascii", "caf\xc3\xa9", "café", false},
		{"US-ASCII", "caf\xe9", "café", true},
		{"iso-8859-1", "na\xefve", "naïve", false},
		{"Latin9", "\xa4", "€", false},
		{"windows-1252", "\x80", "€", false},
		{"gb2312", "\xc4\xe3\xba\xc3", "你好", false},
		{"iso-2022-jp", "\x1b$B$\"\x1b(B", "あ", false},
		{"utf-16", "\x00a\x00b", "ab", false},
		{"utf-16", "\xfe\xff\x00a", "a", false},
		{"utf-16le", "a\x00", "a", false},
		{"ks_c_5601-1987", "\xc7\xd1", "한", false},
		{"utf-8", "bad \xff byte", "bad \ufffd byte", true},
		{"utf-8", "already \ufffd there", "already \ufffd there", false},
		{"x-unheard-of", "caf\xc3\xa9", "café", true},
		{"", "caf\xe9", "caf\ufffd", true},
	}
	for _, tt := range tests {
		got, problem := Decode(tt.charset, []byte(tt.in))
		if got != tt.want || problem != tt.problem {
			t.Errorf("Decode(%q, %q) = %q, %v; want %q, %v", tt.charset, tt.in, got, problem, tt.want, tt.problem)
		}
		if !utf8.ValidString(got) {
			t.Errorf("Decode(%q, %q) is not valid UTF-8", tt.charset, tt.in)
		}
	}
}

func TestReader(t *testing.T) {
	r, err := Reader("koi8-r", strings.NewReader("\xf0\xd2\xc9"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "При" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, name := range []string{"", "utf-7", "x-unheard-of", "   "} {
		if _, err := Reader(name, strings.NewReader("x")); !errors.Is(err, ErrUnknown) {
			t.Errorf("Reader(%q): %v", name, err)
		}
	}
}
