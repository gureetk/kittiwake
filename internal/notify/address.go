package notify

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Target is where notifications go: a topic on an ntfy server.
type Target struct {
	// Server is the address of the server itself, which is what
	// notifications are posted to.
	Server string

	// Topic is the name of the topic.
	Topic string
}

// topicRE is what ntfy accepts as the name of a topic.
var topicRE = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)

// ParseAddress splits the address of a topic, such as
// https://ntfy.example.org/mail, into the server and the topic's name.
//
// The address may be a secret, so the errors say what is wrong with it
// without repeating any of it.
func ParseAddress(address string) (Target, error) {
	u, err := url.Parse(address)
	switch {
	case err != nil:
		// The parser's message quotes its input.
		return Target{}, errors.New("it is not a valid address")
	case u.Scheme != "https":
		return Target{}, errors.New("it must start with https://")
	case u.Host == "" || u.Opaque != "":
		return Target{}, errors.New("it is not a valid address")
	case u.User != nil:
		return Target{}, errors.New("it must not contain a user name or password")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(address, "#"):
		return Target{}, errors.New("it must end with the name of the topic, with no ? or # after it")
	}

	path := strings.TrimSuffix(u.EscapedPath(), "/")
	if strings.Contains(path, "//") {
		return Target{}, errors.New("it is not a valid address")
	}
	cut := strings.LastIndex(path, "/")
	topic := path[cut+1:]
	if !topicRE.MatchString(topic) {
		return Target{}, errors.New("it must end with the name of a topic, which is up to 64 letters, digits, hyphens and underscores")
	}
	return Target{Server: "https://" + u.Host + path[:cut+1], Topic: topic}, nil
}

// maxToken bounds the length of an access token. The ones ntfy hands out
// are a few dozen characters long.
const maxToken = 1024

// CheckToken reports whether token can be sent to a server as an access
// token: it has to fit in an HTTP header as one word. The error does not
// repeat any of it.
func CheckToken(token string) error {
	ok := token != "" && len(token) <= maxToken
	for i := 0; ok && i < len(token); i++ {
		ok = token[i] > ' ' && token[i] < 0x7f
	}
	if !ok {
		return errors.New("it must be a single word of plain letters, digits and punctuation")
	}
	return nil
}
