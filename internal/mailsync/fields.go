package mailsync

import (
	"bytes"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/gureetk/kittiwake/internal/store"
)

// IndexedFields are the header fields the index keeps for every message.
// They cover what JMAP clients show in a list of messages, and what threads
// are built from. Other fields are read from the server when asked for.
var IndexedFields = []string{
	"Date", "From", "Sender", "Reply-To", "To", "Cc", "Bcc", "Subject",
	"Message-ID", "In-Reply-To", "References",
	"List-Id", "List-Post", "List-Unsubscribe", "List-Unsubscribe-Post",
	"Content-Type", "Auto-Submitted", "Importance", "X-Priority",
}

// fields reads header fields leniently: names in lower case, folded lines
// joined, and lines that are not fields skipped. Mail in the wild breaks
// every rule, and a message should be indexed even when its header does.
func fields(raw []byte) map[string][]string {
	out := make(map[string][]string)
	var name string
	var value strings.Builder
	flush := func() {
		if name != "" {
			out[name] = append(out[name], strings.TrimSpace(value.String()))
		}
		name = ""
		value.Reset()
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			flush()
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if name != "" {
				value.WriteByte(' ')
				value.Write(bytes.TrimSpace(line))
			}
			continue
		}
		flush()
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 || bytes.ContainsAny(line[:colon], " \t") {
			continue
		}
		name = strings.ToLower(string(line[:colon]))
		value.Write(line[colon+1:])
	}
	flush()
	return out
}

// messageIDs returns the message identifiers in a field value: each one
// between angle brackets.
func messageIDs(value string) []string {
	var ids []string
	for {
		start := strings.IndexByte(value, '<')
		if start < 0 {
			return ids
		}
		end := strings.IndexByte(value[start:], '>')
		if end < 0 {
			return ids
		}
		if id := strings.TrimSpace(value[start+1 : start+end]); id != "" && !strings.ContainsAny(id, " \t<") {
			ids = append(ids, "<"+id+">")
		}
		value = value[start+end+1:]
	}
}

// ownID returns a message's own Message-ID, or empty if it has none that
// can be read. One without angle brackets is taken if it is a single word.
func ownID(f map[string][]string) string {
	values := f["message-id"]
	if len(values) == 0 {
		return ""
	}
	if ids := messageIDs(values[0]); len(ids) > 0 {
		return ids[0]
	}
	if v := strings.TrimSpace(values[0]); v != "" && !strings.ContainsAny(v, " \t<>") {
		return "<" + v + ">"
	}
	return ""
}

// references returns the Message-IDs a message names as earlier in its
// conversation, oldest first: those in References, then those in
// In-Reply-To.
func references(f map[string][]string) []string {
	var refs []string
	seen := make(map[string]bool)
	for _, field := range []string{"references", "in-reply-to"} {
		for _, v := range f[field] {
			for _, id := range messageIDs(v) {
				if !seen[id] {
					seen[id] = true
					refs = append(refs, id)
				}
			}
		}
	}
	return refs
}

// sentAt returns the time in a message's Date field, or zero.
func sentAt(f map[string][]string) time.Time {
	values := f["date"]
	if len(values) == 0 {
		return time.Time{}
	}
	t, err := mail.ParseDate(values[0])
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// flags turns IMAP flags into what the index keeps. deleted reports a
// message flagged \Deleted, which the index leaves out.
func flags(imapFlags []string) (system store.Flags, keywords []string, deleted bool) {
	keywords = []string{}
	for _, f := range imapFlags {
		switch strings.ToLower(f) {
		case `\seen`:
			system |= store.FlagSeen
		case `\flagged`:
			system |= store.FlagFlagged
		case `\answered`:
			system |= store.FlagAnswered
		case `\draft`:
			system |= store.FlagDraft
		case `\deleted`:
			deleted = true
		default:
			// Other system flags, such as \Recent, have no JMAP keyword.
			// Neither has a keyword that a JMAP client would take for one,
			// such as $seen: the index leaves those out.
			k := strings.ToLower(f)
			if _, system := store.SystemKeywords[k]; !system && f != "" && f[0] != '\\' && validKeyword(f) {
				keywords = append(keywords, k)
			}
		}
	}
	// The index keeps them sorted and once each; in the server's order,
	// a message would count as changed at every sync.
	slices.Sort(keywords)
	return system, slices.Compact(keywords), deleted
}

// validKeyword reports whether a keyword can be given to a JMAP client: 1
// to 255 visible ASCII characters other than ( ) { ] % * " and \.
func validKeyword(k string) bool {
	if len(k) == 0 || len(k) > 255 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte(`(){]%*"\`, c) >= 0 {
			return false
		}
	}
	return true
}
