package jmapmail

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

const (
	// snippetFetch is how much of a message's text is searched for a
	// snippet's preview.
	snippetFetch = 256 << 10
	// maxSnippet is the longest a preview may be, in octets (RFC 8621,
	// 5.1).
	maxSnippet = 255
	// snippetLead is how much of the text before the first match a
	// preview shows, in octets at most.
	snippetLead = 80
)

// searchSnippetGet is SearchSnippet/get (RFC 8621, 5.1): the subject and a
// piece of the body of each message, with what a search matched marked.
// The terms are those of the filter's text, subject and body conditions,
// each matched as a whole, without regard to case, as IMAP SEARCH matches
// them; a condition under NOT marks nothing.
func searchSnippetGet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args struct {
		AccountID string          `json:"accountId"`
		Filter    json.RawMessage `json:"filter"`
		EmailIDs  *[]string       `json:"emailIds"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if args.EmailIDs == nil {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "emailIds is required"}
	}
	if len(*args.EmailIDs) > limits.MaxObjectsInGet {
		return nil, tooLarge
	}
	var terms snippetTerms
	if err := terms.read(args.Filter, false, 0); err != nil {
		return nil, err
	}

	emails, _, err := src.Index.Emails(ctx, *args.EmailIDs)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.Email, len(emails))
	for _, e := range emails {
		byID[e.ID] = e
	}
	boxes, _, _, err := src.Index.Mailboxes(ctx)
	if err != nil {
		return nil, err
	}
	g := &getter{ctx: ctx, src: src, boxes: make(map[string]store.Mailbox, len(boxes))}
	for _, b := range boxes {
		g.boxes[b.ID] = b
	}

	list := []map[string]any{}
	notFound := []string{}
	seen := map[string]bool{}
	for _, id := range *args.EmailIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		e, ok := byID[id]
		if !ok {
			notFound = append(notFound, id)
			continue
		}
		snippet := map[string]any{"emailId": id, "subject": nil, "preview": nil}
		if len(terms.subject) > 0 {
			if subjects := values(parseHeader(e.Header), "Subject"); len(subjects) > 0 {
				if marked, ok := markAll(asText(subjects[len(subjects)-1]), terms.subject); ok {
					snippet["subject"] = marked
				}
			}
		}
		if len(terms.body) > 0 {
			text, err := g.bodyText(e)
			if errors.Is(err, errGone) {
				notFound = append(notFound, id)
				continue
			}
			if err != nil {
				return nil, fromServer(err)
			}
			if marked, ok := excerpt(text, terms.body); ok {
				snippet["preview"] = marked
			}
		}
		list = append(list, snippet)
	}
	if g.stale && src.Stale != nil {
		src.Stale()
	}
	return map[string]any{"accountId": args.AccountID, "list": list, "notFound": nullIfEmptyList(notFound)}, nil
}

// snippetTerms are what a filter searches for, in the subject and in the
// body.
type snippetTerms struct {
	subject, body []string
}

// read collects the terms of a filter. Conditions under NOT are walked so
// that the filter is checked, but their terms are not kept.
func (t *snippetTerms) read(raw json.RawMessage, negated bool, depth int) error {
	if len(raw) == 0 || isNull(raw) {
		return nil
	}
	if depth > 10 {
		return unsupportedFilter("the filter is nested too deeply")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return &jmap.MethodError{Type: "invalidArguments", Description: "a filter is an object"}
	}
	if op, ok := fields["operator"]; ok {
		var operator string
		var conditions []json.RawMessage
		if json.Unmarshal(op, &operator) != nil || json.Unmarshal(fields["conditions"], &conditions) != nil {
			return &jmap.MethodError{Type: "invalidArguments", Description: "a filter operator needs operator and conditions"}
		}
		for _, cond := range conditions {
			if err := t.read(cond, negated || operator == "NOT", depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	add := func(list *[]string, name string) error {
		var term string
		if json.Unmarshal(fields[name], &term) != nil {
			return &jmap.MethodError{Type: "invalidArguments", Description: name + " is a string"}
		}
		if term = strings.TrimSpace(term); term != "" && !negated && !slices.Contains(*list, term) {
			*list = append(*list, term)
		}
		return nil
	}
	for name := range fields {
		var err error
		switch name {
		case "text":
			if err = add(&t.subject, name); err == nil {
				err = add(&t.body, name)
			}
		case "subject":
			err = add(&t.subject, name)
		case "body":
			err = add(&t.body, name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// bodyText returns the plain text of a message's text body, or of its HTML
// body if it has no text, at most about snippetFetch octets of it.
func (g *getter) bodyText(e store.Email) (string, error) {
	s, err := g.summary(e)
	if err != nil {
		return "", err
	}
	text, htmlBody, _ := bodies(s.Structure)
	for _, list := range [][]*part{text, htmlBody} {
		var out []string
		size := 0
		for _, p := range list {
			if p.Type != "text/plain" && p.Type != "text/html" {
				continue
			}
			v, _, _, err := g.content(e, p, 0, snippetFetch)
			if err != nil {
				return "", err
			}
			if pt := plainText(v, p.Type == "text/html"); pt != "" {
				out = append(out, pt)
				size += len(pt)
			}
			if size >= snippetFetch {
				break
			}
		}
		if len(out) > 0 {
			return strings.Join(out, " "), nil
		}
	}
	return "", nil
}

// match is where a term was found, in runes.
type match struct{ start, end int }

// matches finds the terms in text, without regard to case, earliest first
// and, where two start together, the longer, without overlaps.
func matches(text []rune, terms []string) []match {
	lower := make([]rune, len(text))
	for i, r := range text {
		lower[i] = unicode.ToLower(r)
	}
	var lowered [][]rune
	for _, t := range terms {
		rs := []rune(t)
		for i, r := range rs {
			rs[i] = unicode.ToLower(r)
		}
		lowered = append(lowered, rs)
	}
	var out []match
	for i := 0; i < len(lower); {
		best := 0
		for _, t := range lowered {
			if len(t) > best && len(t) <= len(lower)-i && slices.Equal(lower[i:i+len(t)], t) {
				best = len(t)
			}
		}
		if best == 0 {
			i++
			continue
		}
		out = append(out, match{i, i + best})
		i += best
	}
	return out
}

// escapeHTML replaces the three characters RFC 8621 asks to be replaced.
var escapeHTML = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

// markAll returns text with every match marked, and whether there was one.
func markAll(text string, terms []string) (string, bool) {
	runes := []rune(text)
	found := matches(runes, terms)
	if len(found) == 0 {
		return "", false
	}
	var b strings.Builder
	at := 0
	for _, m := range found {
		b.WriteString(escapeHTML(string(runes[at:m.start])))
		b.WriteString("<mark>" + escapeHTML(string(runes[m.start:m.end])) + "</mark>")
		at = m.end
	}
	b.WriteString(escapeHTML(string(runes[at:])))
	return b.String(), true
}

// excerpt returns the piece of text around its first match, with matches
// marked, in at most maxSnippet octets, and whether there was a match. It
// starts a little before the match, at a word where it can.
func excerpt(text string, terms []string) (string, bool) {
	runes := []rune(text)
	found := matches(runes, terms)
	if len(found) == 0 {
		return "", false
	}
	first := found[0]
	if len(escapeHTML(string(runes[first.start:first.end])))+len("<mark></mark>") > maxSnippet {
		return "", false
	}
	start, lead := first.start, 0
	for start > 0 {
		n := len(escapeHTML(string(runes[start-1])))
		if lead+n > snippetLead {
			break
		}
		lead += n
		start--
	}
	if start > 0 {
		// Begin at the start of a word.
		for i := start; i < first.start; i++ {
			if runes[i-1] == ' ' {
				start = i
				break
			}
		}
	}

	var b strings.Builder
	next := 0
	for next < len(found) && found[next].start < start {
		next++
	}
	for i := start; i < len(runes); {
		piece := escapeHTML(string(runes[i]))
		end := i + 1
		if next < len(found) && found[next].start == i {
			m := found[next]
			piece = "<mark>" + escapeHTML(string(runes[m.start:m.end])) + "</mark>"
			end = m.end
			next++
		}
		if b.Len()+len(piece) > maxSnippet {
			break
		}
		b.WriteString(piece)
		i = end
	}
	out := b.String()
	if !utf8.ValidString(out) {
		return "", false
	}
	return strings.TrimSpace(out), true
}
