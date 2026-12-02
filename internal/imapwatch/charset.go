package imapwatch

import "regexp"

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
