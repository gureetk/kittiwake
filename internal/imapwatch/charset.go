package imapwatch

import (
	"fmt"
	"io"
	"regexp"
	"strings"
)

// A name or subject written in anything but ASCII is wrapped in "encoded
// words" that say which character set it uses. Go reads UTF-8, ISO-8859-1
// and ASCII by itself. charsetReader adds the other two sets that Western
// mail software still commonly writes, and some loose spellings of the ones
// Go knows.
//
// Anything else is reported as unsupported. The text is then left encoded,
// which readable turns into "nothing known", so that nobody is ever shown a
// line of gibberish. Reading every character set in use needs large tables,
// and waits for the part of Kittiwake that has to read whole messages.
func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	// A language may follow the name, as in "utf-8*en".
	name, _, _ := strings.Cut(strings.ToLower(charset), "*")

	var decode func(byte) rune
	switch name {
	case "utf-8", "utf8", "us-ascii", "ascii", "ansi_x3.4-1968":
		return input, nil
	case "iso-8859-1", "iso8859-1", "iso_8859-1", "latin1", "latin-1", "l1", "cp819":
		decode = func(b byte) rune { return rune(b) }
	case "windows-1252", "cp1252", "cp-1252", "x-cp1252":
		decode = func(b byte) rune {
			if b >= 0x80 && b <= 0x9f {
				return windows1252[b-0x80]
			}
			return rune(b)
		}
	case "iso-8859-15", "iso8859-15", "iso_8859-15", "latin9", "latin-9", "l9":
		decode = func(b byte) rune {
			if r, ok := latin9[b]; ok {
				return r
			}
			return rune(b)
		}
	default:
		return nil, fmt.Errorf("unsupported character set %q", charset)
	}

	data, err := io.ReadAll(input)
	if err != nil {
		return nil, err
	}
	var text strings.Builder
	for _, b := range data {
		text.WriteRune(decode(b))
	}
	return strings.NewReader(text.String()), nil
}

// windows1252 holds the characters Windows-1252 puts at 0x80 to 0x9F, where
// ISO-8859-1 has control codes. The five unused positions map to the
// replacement character.
var windows1252 = [32]rune{
	0x20ac, 0xfffd, 0x201a, 0x0192, 0x201e, 0x2026, 0x2020, 0x2021,
	0x02c6, 0x2030, 0x0160, 0x2039, 0x0152, 0xfffd, 0x017d, 0xfffd,
	0xfffd, 0x2018, 0x2019, 0x201c, 0x201d, 0x2022, 0x2013, 0x2014,
	0x02dc, 0x2122, 0x0161, 0x203a, 0x0153, 0xfffd, 0x017e, 0x0178,
}

// latin9 holds the eight places where ISO-8859-15 differs from ISO-8859-1.
var latin9 = map[byte]rune{
	0xa4: 0x20ac, 0xa6: 0x0160, 0xa8: 0x0161, 0xb4: 0x017d,
	0xb8: 0x017e, 0xbc: 0x0152, 0xbd: 0x0153, 0xbe: 0x0178,
}

// encodedWord matches an encoded word that was left as it came.
var encodedWord = regexp.MustCompile(`=\?[^?\s]+\?[bBqQ]\?[^?\s]*\?=`)

// readable returns s, or nothing if part of s is still an encoded word,
// which means it is written in a character set this program cannot read.
func readable(s string) string {
	if encodedWord.MatchString(s) {
		return ""
	}
	return s
}
