package notify

import (
	"fmt"
	"strings"
	"unicode"
)

// What a notification says when it has nothing of a message to show.
const (
	titleNewMail = "New mail"
	textNewMail  = "New mail"
)

// The most characters a notification shows of a sender and of a subject. A
// phone shows less than this of either, and ntfy takes more.
const (
	maxTitle = 120
	maxText  = 300
)

// countText says how many messages have arrived.
func countText(messages int) string {
	if messages == 1 {
		return "1 new message"
	}
	return fmt.Sprintf("%d new messages", messages)
}

// clean makes text from a message fit to be shown in a notification.
//
// A sender's name and a subject are whatever a stranger chose to write. The
// result is one line of at most limit characters, in which every run of
// white space or control characters has become a single space. Characters
// that change the direction of the text around them are left out, because
// they can make a line read differently from what it holds, and bytes that
// are not valid text come out as the replacement character.
func clean(s string, limit int) string {
	kept := make([]rune, 0, min(len(s), limit+1))
	gap := false // white space has been skipped since the last character kept
	for _, r := range s {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r):
			gap = true
			continue
		case isDirectionControl(r) || r == '\ufeff':
			continue
		}
		if gap && len(kept) > 0 {
			kept = append(kept, ' ')
		}
		gap = false
		kept = append(kept, r)
		if len(kept) > limit {
			// Cut, and say so. The mark takes the place of the last
			// character, and of a space before it.
			kept = kept[:limit-1]
			return strings.TrimRight(string(kept), " ") + "…"
		}
	}
	return string(kept)
}

// isDirectionControl reports whether r is one of the characters that embed,
// override or isolate the direction of the text that follows. The marks that
// right-to-left text needs for its punctuation are not among them.
func isDirectionControl(r rune) bool {
	return (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}
