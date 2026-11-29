package imapwatch

import (
	"io"
	"regexp"

	"github.com/gureetk/kittiwake/internal/charset"
)

// charsetReader reads the character set of an "encoded word", which is how
// a name or subject in anything but ASCII is written in a message's header.
//
// A set that is not known is reported as unsupported. The text is then left
// encoded, which readable turns into "nothing known", so that nobody is ever
// shown a line of gibberish.
func charsetReader(name string, input io.Reader) (io.Reader, error) {
	return charset.Reader(name, input)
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
