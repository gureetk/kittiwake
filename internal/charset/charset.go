// Package charset reads text written in the character sets mail is written
// in, and turns it into UTF-8.
//
// Names are looked up as web browsers do (the WHATWG Encoding Standard),
// which covers what mail software writes in practice, and then in the IANA
// registry for the rest. A few names that mail software writes but neither
// list knows are accepted as well.
package charset

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// ErrUnknown is returned for a character set that is not known.
var ErrUnknown = errors.New("unknown character set")

// aliases are names seen in mail that the lists do not know.
var aliases = map[string]string{
	"utf8":           "utf-8",
	"cp-1252":        "windows-1252",
	"x-cp1252":       "windows-1252",
	"latin-1":        "iso-8859-1",
	"l1":             "iso-8859-1",
	"cp819":          "iso-8859-1",
	"iso_8859-1":     "iso-8859-1",
	"latin-9":        "iso-8859-15",
	"latin9":         "iso-8859-15",
	"l9":             "iso-8859-15",
	"iso_8859-15":    "iso-8859-15",
	"iso8859-1":      "iso-8859-1",
	"iso8859-15":     "iso-8859-15",
	"ks_c_5601-1987": "euc-kr",
	"x-gbk":          "gbk",
}

// lookup finds the encoding for a character set name. A language may follow
// the name, as in "utf-8*en" (RFC 2231).
func lookup(name string) (encoding.Encoding, error) {
	name, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(name)), "*")
	if a, ok := aliases[name]; ok {
		name = a
	}
	if name == "" {
		return nil, ErrUnknown
	}
	if e, err := htmlindex.Get(name); err == nil {
		// The WHATWG list maps a request for UTF-16 without a byte order
		// mark to little-endian, which suits web pages; mail is big-endian.
		if n, _ := htmlindex.Name(e); n == "utf-16le" && name != "utf-16le" {
			return unicode.UTF16(unicode.BigEndian, unicode.UseBOM), nil
		}
		return e, nil
	}
	if e, err := ianaindex.MIME.Encoding(name); err == nil && e != nil {
		return e, nil
	}
	if e, err := ianaindex.IANA.Encoding(name); err == nil && e != nil {
		return e, nil
	}
	return nil, ErrUnknown
}

// isASCII reports whether a name is one of those for US-ASCII.
func isASCII(name string) bool {
	name, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(name)), "*")
	switch name {
	case "us-ascii", "ascii", "ansi_x3.4-1968", "iso-ir-6", "us", "iso646-us":
		return true
	}
	return false
}

// Reader returns a reader that turns input in the named character set into
// UTF-8. Bytes that do not belong to the set become U+FFFD. It fails only
// for a set that is not known.
func Reader(name string, input io.Reader) (io.Reader, error) {
	if isASCII(name) {
		name = "utf-8" // ASCII is a part of UTF-8; see Decode
	}
	e, err := lookup(name)
	if err != nil {
		return nil, err
	}
	return transform.NewReader(input, e.NewDecoder()), nil
}

// Decode turns text in the named character set into UTF-8. problem reports
// that the text could not be read as it claims to be written: the set is
// not known, in which case the text is read as UTF-8, or the text holds
// bytes that do not belong to the set. Either way the result is valid
// UTF-8, with U+FFFD where something could not be read.
func Decode(name string, text []byte) (out string, problem bool) {
	// Mail that says it is ASCII, or says nothing and so is taken to be,
	// is often UTF-8 in practice, and otherwise most likely Windows-1252.
	if isASCII(name) {
		if utf8.Valid(text) {
			return string(text), false
		}
		got, _ := Decode("windows-1252", text)
		return got, true
	}
	e, err := lookup(name)
	if err != nil {
		return strings.ToValidUTF8(string(text), "\ufffd"), true
	}
	got, _, err := transform.Bytes(e.NewDecoder(), text)
	if err != nil {
		return strings.ToValidUTF8(string(text), "\ufffd"), true
	}
	// A decoder marks bytes it cannot read with U+FFFD. One that was
	// already in the text is not a problem; more of them than before is.
	problem = bytes.Count(got, []byte("\ufffd")) > bytes.Count(text, []byte("\ufffd"))
	if !utf8.Valid(got) {
		return strings.ToValidUTF8(string(got), "\ufffd"), true
	}
	return string(got), problem
}
