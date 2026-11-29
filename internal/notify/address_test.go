package notify

import (
	"strings"
	"testing"
)

func TestParseAddress(t *testing.T) {
	good := []struct {
		address string
		want    Target
	}{
		{"https://ntfy.example.org/mail", Target{"https://ntfy.example.org/", "mail"}},
		{"https://ntfy.example.org/mail/", Target{"https://ntfy.example.org/", "mail"}},
		{"HTTPS://ntfy.example.org/Mail_2-b", Target{"https://ntfy.example.org/", "Mail_2-b"}},
		{"https://ntfy.example.org:8443/mail", Target{"https://ntfy.example.org:8443/", "mail"}},
		{"https://192.0.2.7/mail", Target{"https://192.0.2.7/", "mail"}},
		{"https://[2001:db8::7]:8443/mail", Target{"https://[2001:db8::7]:8443/", "mail"}},
		{"https://example.org/push/mail", Target{"https://example.org/push/", "mail"}},
		{"https://ntfy.example.org/" + strings.Repeat("a", 64), Target{"https://ntfy.example.org/", strings.Repeat("a", 64)}},
	}
	for _, tt := range good {
		got, err := ParseAddress(tt.address)
		if err != nil || got != tt.want {
			t.Errorf("ParseAddress(%q) = %+v, %v, want %+v", tt.address, got, err, tt.want)
		}
	}

	bad := []struct {
		address string
		want    string // part of the error
	}{
		{"", "https://"},
		{"ntfy.example.org/mail", "https://"},
		{"http://ntfy.example.org/mail", "https://"},
		{"ntfys://ntfy.example.org/mail", "https://"},
		{"https:///mail", "not a valid address"},
		{"https:mail", "not a valid address"},
		{"https://ntfy.example.org:port/mail", "not a valid address"},
		{" https://ntfy.example.org/mail", "not a valid address"},
		{"https://ntfy.example.org/ma\nil", "not a valid address"},
		{"https://user:S3cretPassword@ntfy.example.org/mail", "user name or password"},
		{"https://user@ntfy.example.org/mail", "user name or password"},
		{"https://ntfy.example.org", "name of a topic"},
		{"https://ntfy.example.org/", "name of a topic"},
		{"https://ntfy.example.org//", "name of a topic"},
		{"https://ntfy.example.org/mail personal", "name of a topic"},
		{"https://ntfy.example.org/mail.personal", "name of a topic"},
		{"https://ntfy.example.org/mail%2Fpersonal", "name of a topic"},
		{"https://ntfy.example.org/m%61il", "name of a topic"},
		{"https://ntfy.example.org/" + strings.Repeat("a", 65), "name of a topic"},
		{"https://ntfy.example.org/mail,alerts", "name of a topic"},
		{"https://ntfy.example.org//mail", "not a valid address"},
		{"https://ntfy.example.org/upS3cretTopic1?up=1", "no ? or #"},
		{"https://ntfy.example.org/mail?", "no ? or #"},
		{"https://ntfy.example.org/mail#top", "no ? or #"},
		{"https://ntfy.example.org/mail#", "no ? or #"},
	}
	for _, tt := range bad {
		got, err := ParseAddress(tt.address)
		if err == nil {
			t.Errorf("ParseAddress(%q) = %+v, want an error", tt.address, got)
			continue
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("ParseAddress(%q): got error %q, want one saying %q", tt.address, err, tt.want)
		}
		// The address may be a secret, whatever is wrong with it.
		for _, part := range []string{"example", "mail", "S3cret", "personal", "port"} {
			if strings.Contains(err.Error(), part) {
				t.Errorf("ParseAddress(%q): the error repeats %q from the address: %v", tt.address, part, err)
			}
		}
	}
}

func TestCheckToken(t *testing.T) {
	for _, token := range []string{"tk_0123456789abcdefghijklmnopqrs", "x", "a-b.c~d!e=", strings.Repeat("a", 1024)} {
		if err := CheckToken(token); err != nil {
			t.Errorf("CheckToken(%q): %v", token, err)
		}
	}
	for _, token := range []string{"", " ", "two words", "tk_S3cret ", "\ttk_S3cret", "tk_S3cret\r\nX-Other: 1", "tk_S3crét", "tk_S3cret\x00", strings.Repeat("a", 1025)} {
		err := CheckToken(token)
		if err == nil {
			t.Errorf("CheckToken(%q): accepted", token)
			continue
		}
		if strings.Contains(err.Error(), "S3cr") || strings.Contains(err.Error(), "words") {
			t.Errorf("CheckToken(%q): the error repeats part of the token: %v", token, err)
		}
	}
}
