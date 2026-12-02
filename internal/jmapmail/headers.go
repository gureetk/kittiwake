package jmapmail

import (
	"bytes"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/gureetk/kittiwake/internal/charset"
)

// field is one header field as it appears in a message: its name, and its
// value from just after the colon to just before the final line break,
// folding included.
type field struct {
	name, value string
}

// parseHeader splits a header block into its fields. Lines that are not
// fields are skipped, and the block ends at the first empty line.
func parseHeader(raw []byte) []field {
	var out []field
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			break
		}
		if trimmed[0] == ' ' || trimmed[0] == '\t' {
			if len(out) > 0 {
				out[len(out)-1].value += "\r\n" + string(trimmed)
			}
			continue
		}
		colon := bytes.IndexByte(trimmed, ':')
		if colon <= 0 || bytes.ContainsAny(trimmed[:colon], " \t") {
			continue
		}
		out = append(out, field{name: string(trimmed[:colon]), value: string(trimmed[colon+1:])})
	}
	return out
}

// values returns the values of every field with the given name, in order.
func values(fields []field, name string) []string {
	var out []string
	for _, f := range fields {
		if strings.EqualFold(f.name, name) {
			out = append(out, f.value)
		}
	}
	return out
}

// wordDecoder decodes RFC 2047 encoded words in any character set the
// charset package knows.
var wordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

// unfold joins folded lines.
func unfold(v string) string {
	v = strings.ReplaceAll(v, "\r\n", "")
	return strings.ReplaceAll(v, "\n", "")
}

// asRaw is the Raw form: the value as it is, made valid UTF-8.
func asRaw(v string) string { return strings.ToValidUTF8(v, "\ufffd") }

// asText is the Text form: unfolded, encoded words decoded, and trimmed.
// A word that cannot be decoded is left as it is.
func asText(v string) string {
	v = unfold(v)
	if decoded, err := wordDecoder.DecodeHeader(v); err == nil {
		v = decoded
	}
	return strings.TrimSpace(strings.ToValidUTF8(v, "\ufffd"))
}

// address is the JMAP EmailAddress type.
type address struct {
	Name  *string `json:"name"`
	Email string  `json:"email"`
}

// group is the JMAP EmailAddressGroup type.
type group struct {
	Name      *string   `json:"name"`
	Addresses []address `json:"addresses"`
}

// asGroupedAddresses is the GroupedAddresses form. Addresses outside any
// group go in groups without a name.
func asGroupedAddresses(v string) []group {
	v = unfold(v)
	var groups []group
	var loose []address
	flush := func() {
		if len(loose) > 0 {
			groups = append(groups, group{Addresses: loose})
			loose = nil
		}
	}
	for _, item := range splitTop(v, ',', true) {
		if name, members, ok := groupSyntax(item); ok {
			flush()
			n := asText(name)
			g := group{Name: &n, Addresses: []address{}}
			for _, m := range splitTop(members, ',', false) {
				g.Addresses = append(g.Addresses, parseAddresses(m)...)
			}
			groups = append(groups, g)
			continue
		}
		loose = append(loose, parseAddresses(item)...)
	}
	flush()
	if groups == nil {
		groups = []group{}
	}
	return groups
}

// asAddresses is the Addresses form: every address, groups flattened.
func asAddresses(v string) []address {
	out := []address{}
	for _, g := range asGroupedAddresses(v) {
		out = append(out, g.Addresses...)
	}
	return out
}

// groupSyntax splits "name: a, b;" into its name and members.
func groupSyntax(item string) (name, members string, ok bool) {
	colon := indexTop(item, ':')
	if colon < 0 {
		return "", "", false
	}
	rest := strings.TrimSpace(item[colon+1:])
	rest = strings.TrimSuffix(rest, ";")
	return strings.TrimSpace(item[:colon]), rest, true
}

// parseAddresses reads one entry of an address list, leniently: what the
// standard parser cannot read is taken apart by hand, and an entry with no
// address in it at all gives nothing.
func parseAddresses(item string) []address {
	item = strings.TrimSpace(item)
	if item == "" {
		return nil
	}
	parser := mail.AddressParser{WordDecoder: wordDecoder}
	if list, err := parser.ParseList(item); err == nil {
		out := make([]address, 0, len(list))
		for _, a := range list {
			out = append(out, newAddress(a.Name, a.Address))
		}
		return out
	}
	// "Name <address>" with something the parser does not like in the
	// name, or an address that breaks the rules a little.
	if lt := strings.LastIndexByte(item, '<'); lt >= 0 {
		if gt := strings.IndexByte(item[lt:], '>'); gt > 0 {
			name := strings.Trim(strings.TrimSpace(item[:lt]), `"`)
			return []address{newAddress(asText(name), strings.TrimSpace(item[lt+1:lt+gt]))}
		}
	}
	if strings.Contains(item, "@") && !strings.ContainsAny(item, " \t<>\"") {
		return []address{newAddress("", item)}
	}
	return nil
}

func newAddress(name, email string) address {
	a := address{Email: strings.ToValidUTF8(email, "\ufffd")}
	if name = strings.TrimSpace(name); name != "" {
		name = strings.ToValidUTF8(name, "\ufffd")
		a.Name = &name
	}
	return a
}

// splitTop splits s at sep where sep is outside quotes, comments and angle
// brackets. With groups, a separator inside "name: ... ;" does not split.
func splitTop(s string, sep byte, groups bool) []string {
	var out []string
	depthComment, depthAngle, inGroup, inQuote := 0, 0, false, false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuote:
			if c == '\\' {
				i++
			} else if c == '"' {
				inQuote = false
			}
		case c == '"':
			inQuote = true
		case c == '(':
			depthComment++
		case c == ')' && depthComment > 0:
			depthComment--
		case depthComment > 0:
		case c == '<':
			depthAngle++
		case c == '>' && depthAngle > 0:
			depthAngle--
		case depthAngle > 0:
		case groups && c == ':':
			inGroup = true
		case groups && c == ';':
			inGroup = false
		case c == sep && !inGroup:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// indexTop finds c outside quotes, comments and angle brackets.
func indexTop(s string, c byte) int {
	parts := splitTop(s, c, false)
	if len(parts) < 2 {
		return -1
	}
	return len(parts[0])
}

var msgIDRE = regexp.MustCompile(`<([^<>\s]+)>`)

// asMessageIDs is the MessageIds form: the identifiers without their angle
// brackets, or nil if there are none.
func asMessageIDs(v string) []string {
	var out []string
	for _, m := range msgIDRE.FindAllStringSubmatch(unfold(v), -1) {
		out = append(out, strings.ToValidUTF8(m[1], "\ufffd"))
	}
	return out
}

// asDate is the Date form: the time with the offset it was written with,
// or nil if it cannot be read.
func asDate(v string) *string {
	v = strings.TrimSpace(stripComments(unfold(v)))
	t, err := mail.ParseDate(v)
	if err != nil {
		return nil
	}
	s := t.Format(time.RFC3339)
	return &s
}

// stripComments removes parenthesised comments, as in
// "Tue, 3 Nov 2026 10:00:00 +0100 (CET)".
func stripComments(v string) string {
	var b strings.Builder
	depth := 0
	for _, r := range v {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}

var urlRE = regexp.MustCompile(`<([^<>\s]+)>`)

// asURLs is the URLs form, for fields such as List-Unsubscribe: what is
// between angle brackets, or nil if nothing is.
func asURLs(v string) []string {
	var out []string
	for _, m := range urlRE.FindAllStringSubmatch(unfold(v), -1) {
		out = append(out, strings.ToValidUTF8(m[1], "\ufffd"))
	}
	return out
}

// headerProperty is a parsed "header:" property name (RFC 8621, 4.1.3).
type headerProperty struct {
	name string // the field name as asked
	form string // Raw, Text, Addresses, GroupedAddresses, MessageIds, Date or URLs
	all  bool
}

// parseHeaderProperty reads "header:{name}[:as{Form}][:all]".
func parseHeaderProperty(p string) (headerProperty, bool) {
	rest, ok := strings.CutPrefix(p, "header:")
	if !ok || rest == "" {
		return headerProperty{}, false
	}
	parts := strings.Split(rest, ":")
	h := headerProperty{name: parts[0], form: "Raw"}
	if h.name == "" || strings.ContainsAny(h.name, " \t") {
		return headerProperty{}, false
	}
	for _, part := range parts[1:] {
		switch {
		case part == "all" && !h.all:
			h.all = true
		case strings.HasPrefix(part, "as") && h.form == "Raw" && !h.all:
			h.form = part[2:]
			switch h.form {
			case "Raw", "Text", "Addresses", "GroupedAddresses", "MessageIds", "Date", "URLs":
			default:
				return headerProperty{}, false
			}
		default:
			return headerProperty{}, false
		}
	}
	return h, true
}

// value returns the property's value from a message's header fields: the
// last instance of the field, or every instance with :all.
func (h headerProperty) value(fields []field) any {
	vals := values(fields, h.name)
	convert := func(v string) any {
		switch h.form {
		case "Text":
			return asText(v)
		case "Addresses":
			return asAddresses(v)
		case "GroupedAddresses":
			return asGroupedAddresses(v)
		case "MessageIds":
			if ids := asMessageIDs(v); ids != nil {
				return ids
			}
			return nil
		case "Date":
			if d := asDate(v); d != nil {
				return *d
			}
			return nil
		case "URLs":
			if u := asURLs(v); u != nil {
				return u
			}
			return nil
		}
		return asRaw(v)
	}
	if h.all {
		out := make([]any, len(vals))
		for i, v := range vals {
			out[i] = convert(v)
		}
		return out
	}
	if len(vals) == 0 {
		return nil
	}
	return convert(vals[len(vals)-1])
}

// text is how much header text the property's value is made from, at
// most: every instance of the field, though without :all only the last is
// used.
func (h headerProperty) text(fields []field) int {
	n := 0
	for _, v := range values(fields, h.name) {
		n += len(v)
	}
	return n
}

// readAllLimited reads at most n bytes.
func readAllLimited(r io.Reader, n int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, n))
}
