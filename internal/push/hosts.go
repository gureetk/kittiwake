package push

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// ParseHost checks one entry of a list of allowed hosts and returns it in
// the form used for matching.
//
// An entry is a host name or an IP address, optionally followed by a port:
// "ntfy.example.org", "ntfy.example.org:8443", "192.0.2.10" or "[2001:db8::1]:8443".
// Without a port it stands for port 443 and no other.
func ParseHost(entry string) (string, error) {
	switch {
	case entry == "":
		return "", errors.New("an allowed host is empty")
	case strings.Contains(entry, "*"):
		return "", fmt.Errorf("%q: wildcards are not supported; list each host", entry)
	case strings.Contains(entry, "://") || strings.ContainsAny(entry, "/?#@ \t"):
		return "", fmt.Errorf("%q is not a host name; write the name alone, without https:// or a path", entry)
	}

	host, port := entry, "443"
	if _, err := netip.ParseAddr(entry); err != nil {
		// Not a bare IP address, so a colon can only introduce a port.
		if h, p, err := net.SplitHostPort(entry); err == nil {
			host, port = h, p
		} else if strings.HasPrefix(entry, "[") && strings.HasSuffix(entry, "]") {
			host = entry[1 : len(entry)-1]
		} else if strings.ContainsAny(entry, ":[]") {
			return "", fmt.Errorf("%q is not a host name with an optional port", entry)
		}
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", fmt.Errorf("%q has no valid port", entry)
	}
	host, err := canonicalHost(host)
	if err != nil {
		return "", fmt.Errorf("%q: %w", entry, err)
	}
	return net.JoinHostPort(host, port), nil
}

// canonicalHost puts a host name or IP address into one spelling, so that
// two ways of writing the same host compare as equal.
func canonicalHost(host string) (string, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String(), nil
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return "", errors.New("the host name is empty")
	}
	for _, r := range host {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_'
		if !ok {
			return "", errors.New("the host name has a character that is not allowed; write an international name in its xn-- form")
		}
	}
	return host, nil
}

// hostKey returns the allowlist key for the host and port a URL points at.
func hostKey(u *url.URL) (string, error) {
	host, err := canonicalHost(u.Hostname())
	if err != nil {
		return "", err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(host, port), nil
}
