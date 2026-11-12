package push

import (
	"strings"
	"testing"
)

func TestParseHost(t *testing.T) {
	accepted := []struct {
		entry string
		want  string
	}{
		{"ntfy.example.org", "ntfy.example.org:443"},
		{"NTFY.Example.Org", "ntfy.example.org:443"},
		{"ntfy.example.org.", "ntfy.example.org:443"},
		{"ntfy.example.org:8443", "ntfy.example.org:8443"},
		{"ntfy", "ntfy:443"},
		{"push_server.example.org", "push_server.example.org:443"},
		{"xn--bcher-kva.example", "xn--bcher-kva.example:443"},
		{"192.0.2.10", "192.0.2.10:443"},
		{"192.0.2.10:8443", "192.0.2.10:8443"},
		{"2001:db8::1", "[2001:db8::1]:443"},
		{"[2001:db8::1]", "[2001:db8::1]:443"},
		{"[2001:db8::1]:8443", "[2001:db8::1]:8443"},
		{"[2001:DB8:0:0:0:0:0:1]:8443", "[2001:db8::1]:8443"},
	}
	for _, tt := range accepted {
		got, err := ParseHost(tt.entry)
		if err != nil {
			t.Errorf("%q: %v", tt.entry, err)
		} else if got != tt.want {
			t.Errorf("%q became %q, want %q", tt.entry, got, tt.want)
		}
	}

	rejected := []struct {
		entry string
		want  string
	}{
		{"", "empty"},
		{"*", "wildcards"},
		{"*.example.org", "wildcards"},
		{"https://ntfy.example.org", "without https://"},
		{"ntfy.example.org/up123", "without https://"},
		{"user@ntfy.example.org", "without https://"},
		{"ntfy.example.org ", "without https://"},
		{"ntfy.example.org:", "no valid port"},
		{"ntfy.example.org:0", "no valid port"},
		{"ntfy.example.org:70000", "no valid port"},
		{"ntfy.example.org:https", "no valid port"},
		{":443", "host name is empty"},
		{"ntfy:example:org", "not a host name"},
		{"[2001:db8::1", "not a host name"},
		{"bücher.example", "xn--"},
	}
	for _, tt := range rejected {
		got, err := ParseHost(tt.entry)
		if err == nil {
			t.Errorf("%q was accepted as %q", tt.entry, got)
		} else if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: error %q does not mention %q", tt.entry, err, tt.want)
		}
	}
}
