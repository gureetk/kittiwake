package jmapmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/mailsync"
	"github.com/gureetk/kittiwake/internal/store"
)

// emailProperties are the Email properties served, in the order RFC 8621
// lists them. The default list leaves out "headers" and "bodyStructure".
var (
	emailProperties = []string{
		"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt",
		"headers", "messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo",
		"subject", "sentAt", "bodyStructure", "bodyValues", "textBody", "htmlBody", "attachments",
		"hasAttachment", "preview",
	}
	defaultEmailProperties = slices.DeleteFunc(slices.Clone(emailProperties), func(p string) bool {
		return p == "headers" || p == "bodyStructure"
	})
	defaultBodyProperties = []string{"partId", "blobId", "size", "name", "type", "charset", "disposition", "cid", "language", "location"}
	bodyProperties        = append(slices.Clone(defaultBodyProperties), "headers", "subParts")
)

// Limits on what is fetched from the server for one message, and for one
// call.
const (
	maxHeaderFetch  = 1 << 20  // a whole header block
	maxValueFetch   = 16 << 20 // a text part, when the client sets no limit
	previewFetch    = 16 << 10 // the start of the part a preview is made from
	maxEmailsPerGet = 1000
)

// maxValuesPerGet is how much text one Email/get returns as body values,
// over all its messages. It is all in memory until the answer has gone, and
// a call may ask for every text part of a thousand messages. Values past
// the limit come back cut short, or empty, and marked as truncated; a
// client that wants the rest asks again for fewer messages. Tests lower it.
var maxValuesPerGet int64 = 32 << 20

// maxHeadersPerGet is how much header text one Email/get holds, over all
// its messages and parts: the header blocks it fetches from the server, and
// the fields it returns under "headers" and "header:" properties, with the
// names of the latter. A client
// may ask for the same fields under many such properties, a name's case
// differing in each, and each holds a copy of them. Past the limit the call
// fails, since a header cut short could be taken for the whole of it; a
// client that wants that much asks for fewer messages at a time. Tests
// lower it.
var maxHeadersPerGet int64 = 32 << 20

type emailGetArgs struct {
	getArgs
	BodyProperties      *[]string `json:"bodyProperties"`
	FetchTextBodyValues bool      `json:"fetchTextBodyValues"`
	FetchHTMLBodyValues bool      `json:"fetchHTMLBodyValues"`
	FetchAllBodyValues  bool      `json:"fetchAllBodyValues"`
	MaxBodyValueBytes   int       `json:"maxBodyValueBytes"`
}

// summary is what is kept in the index from a message's body. A message
// never changes, so it is worked out once.
type summary struct {
	Structure *part   `json:"s"`
	Preview   *string `json:"p,omitempty"`
}

func emailGet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args emailGetArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if args.IDs == nil {
		return nil, tooLarge // every message in the mailbox at once: too many, as a rule
	}
	if len(*args.IDs) > min(limits.MaxObjectsInGet, maxEmailsPerGet) {
		return nil, tooLarge
	}
	if args.MaxBodyValueBytes < 0 {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "maxBodyValueBytes is negative"}
	}
	isHeader := func(p string) bool { _, ok := parseHeaderProperty(p); return ok }
	props := defaultEmailProperties
	if args.Properties != nil {
		if props, err = properties(args.Properties, emailProperties, isHeader, "id"); err != nil {
			return nil, err
		}
	}
	partProps := defaultBodyProperties
	if args.BodyProperties != nil {
		if partProps, err = properties(args.BodyProperties, bodyProperties, isHeader, ""); err != nil {
			return nil, err
		}
	}

	emails, state, err := src.Index.Emails(ctx, *args.IDs)
	if err != nil {
		return nil, err
	}
	boxes, err := src.Index.Mailboxes(ctx)
	if err != nil {
		return nil, err
	}
	g := &getter{ctx: ctx, src: src, args: &args, props: props, partProps: partProps, boxes: make(map[string]store.Mailbox),
		values: maxValuesPerGet, headers: maxHeadersPerGet}
	for _, b := range boxes {
		g.boxes[b.ID] = b
	}

	byID := make(map[string]store.Email, len(emails))
	for _, e := range emails {
		byID[e.ID] = e
	}
	list := []map[string]any{}
	notFound := []string{}
	done := map[string]bool{}
	for _, id := range *args.IDs {
		if done[id] {
			continue
		}
		done[id] = true
		e, ok := byID[id]
		if !ok {
			notFound = append(notFound, id)
			continue
		}
		obj, err := g.email(e)
		if errors.Is(err, errGone) {
			notFound = append(notFound, id)
			continue
		}
		if err != nil {
			return nil, err
		}
		list = append(list, obj)
	}
	if g.stale && src.Stale != nil {
		src.Stale()
	}
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}

// errGone is a message the index has and the server no longer does.
var errGone = errors.New("the message is gone from the server")

// getter builds Email objects for one call.
type getter struct {
	ctx       context.Context
	src       *Source
	args      *emailGetArgs
	props     []string
	partProps []string
	boxes     map[string]store.Mailbox
	stale     bool  // the server and the index disagree somewhere
	root      *part // the structure of the message being built
	values    int64 // bytes of body values the call may still return
	headers   int64 // bytes of header text the call may still hold
}

// spend takes n bytes of header text from what the call may hold, and
// fails the call once it has taken more.
func (g *getter) spend(n int) error {
	g.headers -= int64(n)
	if g.headers < 0 {
		return &jmap.MethodError{Type: "requestTooLarge",
			Description: fmt.Sprintf("the header fields asked for come to more than %d bytes; ask for fewer messages at a time", maxHeadersPerGet)}
	}
	return nil
}

// headerText is how much text a list of header fields holds.
func headerText(fields []field) int {
	n := 0
	for _, f := range fields {
		n += len(f.name) + len(f.value)
	}
	return n
}

// indexed reports whether a header field is one the index keeps.
func indexed(name string) bool {
	return slices.ContainsFunc(mailsync.IndexedFields, func(f string) bool { return strings.EqualFold(f, name) })
}

func (g *getter) email(e store.Email) (map[string]any, error) {
	want := func(p string) bool { return slices.Contains(g.props, p) }
	obj := map[string]any{"id": e.ID}

	if want("blobId") {
		obj["blobId"] = messageBlob(e.ID)
	}
	if want("threadId") {
		obj["threadId"] = e.ThreadID
	}
	if want("mailboxIds") {
		obj["mailboxIds"] = map[string]bool{e.MailboxID: true}
	}
	if want("keywords") {
		obj["keywords"] = keywords(e)
	}
	if want("size") {
		obj["size"] = e.Size
	}
	if want("receivedAt") {
		obj["receivedAt"] = e.Received.UTC().Format(time.RFC3339)
	}

	// Header fields: from the index where it keeps them, from the server
	// for the rest.
	fields := parseHeader(e.Header)
	full := want("headers")
	for _, p := range g.props {
		if h, ok := parseHeaderProperty(p); ok && !indexed(h.name) {
			full = true
		}
	}
	if full {
		raw, err := g.fetch(e, imapread.Section{Specifier: imap.PartSpecifierHeader}, maxHeaderFetch)
		if err != nil {
			return nil, err
		}
		if err := g.spend(len(raw)); err != nil {
			return nil, err
		}
		fields = parseHeader(raw)
	}
	headerValue := func(name, form string) any {
		return headerProperty{name: name, form: form}.value(fields)
	}
	for _, p := range g.props {
		switch p {
		case "headers":
			if err := g.spend(headerText(fields)); err != nil {
				return nil, err
			}
			list := make([]map[string]string, len(fields))
			for i, f := range fields {
				list[i] = map[string]string{"name": f.name, "value": asRaw(f.value)}
			}
			obj[p] = list
		case "messageId":
			obj[p] = headerValue("Message-ID", "MessageIds")
		case "inReplyTo":
			obj[p] = headerValue("In-Reply-To", "MessageIds")
		case "references":
			obj[p] = headerValue("References", "MessageIds")
		case "sender", "from", "to", "cc", "bcc":
			obj[p] = headerValue(p, "Addresses")
		case "replyTo":
			obj[p] = headerValue("Reply-To", "Addresses")
		case "subject":
			obj[p] = headerValue("Subject", "Text")
		case "sentAt":
			obj[p] = headerValue("Date", "Date")
		default:
			if h, ok := parseHeaderProperty(p); ok {
				// Its name is counted too, as each object holds it: a
				// client may ask for any number of fields that are not
				// there.
				if err := g.spend(len(p) + h.text(fields)); err != nil {
					return nil, err
				}
				obj[p] = h.value(fields)
			}
		}
	}

	needsBody := slices.ContainsFunc(g.props, func(p string) bool {
		switch p {
		case "bodyStructure", "bodyValues", "textBody", "htmlBody", "attachments", "hasAttachment", "preview":
			return true
		}
		return false
	})
	if !needsBody {
		return obj, nil
	}
	sum, err := g.summary(e)
	if err != nil {
		return nil, err
	}
	root := sum.Structure
	g.root = root
	text, htmlBody, attachments := bodies(root)

	if want("bodyStructure") {
		v, err := g.partObject(e, root, true)
		if err != nil {
			return nil, err
		}
		obj["bodyStructure"] = v
	}
	for name, list := range map[string][]*part{"textBody": text, "htmlBody": htmlBody, "attachments": attachments} {
		if !want(name) {
			continue
		}
		out := []map[string]any{}
		for _, p := range list {
			v, err := g.partObject(e, p, false)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		obj[name] = out
	}
	if want("hasAttachment") {
		obj["hasAttachment"] = len(attachments) > 0
	}
	if want("preview") {
		if sum.Preview == nil {
			p, err := g.preview(e, text, htmlBody)
			if err != nil {
				return nil, err
			}
			sum.Preview = &p
			g.save(e, sum)
		}
		obj["preview"] = *sum.Preview
	}
	if want("bodyValues") {
		values, err := g.bodyValues(e, root, text, htmlBody)
		if err != nil {
			return nil, err
		}
		obj["bodyValues"] = values
	}
	return obj, nil
}

// keywords returns a message's JMAP keywords.
func keywords(e store.Email) map[string]bool {
	out := map[string]bool{}
	for k, f := range store.SystemKeywords {
		if e.Flags&f != 0 {
			out[k] = true
		}
	}
	for _, k := range e.Keywords {
		out[k] = true
	}
	return out
}

// summary returns what is known of a message's body, fetching its
// structure from the server the first time.
func (g *getter) summary(e store.Email) (*summary, error) {
	if e.Summary != nil {
		var s summary
		if err := json.Unmarshal(e.Summary, &s); err == nil && s.Structure != nil {
			return &s, nil
		}
	}
	box, ok := g.boxes[e.MailboxID]
	if !ok {
		return nil, errGone
	}
	bs, err := g.src.Reader.Structure(g.ctx, box.Name, box.UIDValidity, e.UID)
	if err != nil {
		return nil, g.serverError(err)
	}
	if bs == nil {
		g.stale = true
		return nil, errGone
	}
	s := &summary{Structure: fromStructure(bs)}
	g.save(e, s)
	return s, nil
}

// save keeps a summary in the index. Failing to is no reason to fail the
// call; it is worked out again next time.
func (g *getter) save(e store.Email, s *summary) {
	if b, err := json.Marshal(s); err == nil {
		_ = g.src.Index.SetSummary(g.ctx, e.ID, b)
	}
}

// fetch reads a section of a message from the server, at most limit bytes.
func (g *getter) fetch(e store.Email, s imapread.Section, limit int64) ([]byte, error) {
	box, ok := g.boxes[e.MailboxID]
	if !ok {
		return nil, errGone
	}
	if s.Length == 0 {
		s.Length = limit
	}
	r, err := g.src.Reader.Open(g.ctx, box.Name, box.UIDValidity, e.UID, s)
	if err != nil {
		return nil, g.serverError(err)
	}
	data, err := readAllLimited(r, limit)
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, g.serverError(err)
	}
	return data, nil
}

// serverError sorts out a failure to read from the server: a message or
// folder that has gone, or the server failing.
func (g *getter) serverError(err error) error {
	switch {
	case errors.Is(err, imapread.ErrNoMessage), errors.Is(err, imapread.ErrRenumbered), errors.Is(err, imapread.ErrNoFolder):
		g.stale = true
		return errGone
	case errors.Is(err, context.Canceled):
		return err
	}
	return fromServer(fmt.Errorf("reading a message: %w", err))
}

// partObject builds a JMAP EmailBodyPart.
func (g *getter) partObject(e store.Email, p *part, withSub bool) (map[string]any, error) {
	obj := map[string]any{}
	var fields []field
	needHeaders := slices.ContainsFunc(g.partProps, func(prop string) bool {
		return prop == "headers" || strings.HasPrefix(prop, "header:")
	})
	if needHeaders && !p.multipart() {
		// A part's own header is its MIME header, except for a message
		// that is not multipart, whose one part's header is the message's.
		s := imapread.Section{Specifier: imap.PartSpecifierHeader}
		if path, ok := sectionPath(p.Section); ok && p != g.root {
			s = imapread.Section{Specifier: imap.PartSpecifierMIME, Part: path}
		}
		raw, err := g.fetch(e, s, maxHeaderFetch)
		if err != nil {
			return nil, err
		}
		if err := g.spend(len(raw)); err != nil {
			return nil, err
		}
		fields = parseHeader(raw)
	}
	null := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	for _, prop := range g.partProps {
		switch prop {
		case "partId":
			obj[prop] = null(p.Section)
			if p.multipart() {
				obj[prop] = nil
			}
		case "blobId":
			obj[prop] = nil
			if !p.multipart() {
				obj[prop] = partBlob(e.ID, p.Section)
			}
		case "size":
			obj[prop] = p.decodedSize()
		case "headers":
			if err := g.spend(headerText(fields)); err != nil {
				return nil, err
			}
			list := []map[string]string{}
			for _, f := range fields {
				list = append(list, map[string]string{"name": f.name, "value": asRaw(f.value)})
			}
			obj[prop] = list
		case "name":
			obj[prop] = null(p.name())
		case "type":
			obj[prop] = p.Type
		case "charset":
			obj[prop] = null(p.charset())
		case "disposition":
			obj[prop] = null(p.Disposition)
		case "cid":
			obj[prop] = null(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(p.ID), "<"), ">"))
		case "language":
			if len(p.Language) == 0 {
				obj[prop] = nil
			} else {
				obj[prop] = p.Language
			}
		case "location":
			obj[prop] = null(p.Location)
		case "subParts":
			// Handled below, for every multipart in a structure.
		default:
			if h, ok := parseHeaderProperty(prop); ok {
				if err := g.spend(len(prop) + h.text(fields)); err != nil {
					return nil, err
				}
				obj[prop] = h.value(fields)
			}
		}
	}
	// A structure is not one without its branches, whatever the client
	// listed.
	if withSub && p.multipart() {
		subs := []map[string]any{}
		for _, s := range p.Sub {
			v, err := g.partObject(e, s, true)
			if err != nil {
				return nil, err
			}
			subs = append(subs, v)
		}
		obj["subParts"] = subs
	}
	return obj, nil
}

// content reads and decodes a text part, at most max bytes of it once
// decoded if max is above zero.
func (g *getter) content(e store.Email, p *part, max int, fetchLimit int64) (value string, problem, truncated bool, err error) {
	path, ok := sectionPath(p.Section)
	if !ok {
		return "", false, false, nil
	}
	raw, err := g.fetch(e, imapread.Section{Part: path}, fetchLimit)
	if err != nil {
		return "", false, false, err
	}
	cut := int64(len(raw)) >= fetchLimit && p.Size > fetchLimit
	value, problem, truncated = textValue(p, raw, max, cut)
	return value, problem, truncated, nil
}

// preview works out a message's preview from the start of its first text
// part, or its first HTML part if it has no text.
func (g *getter) preview(e store.Email, text, htmlBody []*part) (string, error) {
	for _, list := range [][]*part{text, htmlBody} {
		for _, p := range list {
			if p.Type != "text/plain" && p.Type != "text/html" {
				continue
			}
			v, _, _, err := g.content(e, p, 0, previewFetch)
			if err != nil {
				return "", err
			}
			if pv := preview(v, p.Type == "text/html"); pv != "" {
				return pv, nil
			}
		}
	}
	return "", nil
}

// bodyValues fetches the text of the parts the client asked for.
func (g *getter) bodyValues(e store.Email, root *part, text, htmlBody []*part) (map[string]any, error) {
	var parts []*part
	add := func(list []*part) {
		for _, p := range list {
			if strings.HasPrefix(p.Type, "text/") && !slices.Contains(parts, p) {
				parts = append(parts, p)
			}
		}
	}
	if g.args.FetchAllBodyValues {
		add(root.leaves())
	}
	if g.args.FetchTextBodyValues {
		add(text)
	}
	if g.args.FetchHTMLBodyValues {
		add(htmlBody)
	}
	limit := int64(maxValueFetch)
	if g.args.MaxBodyValueBytes > 0 {
		// Enough of the stored text for the decoded value to fill the
		// limit: base64 and quoted-printable take more room than what they
		// encode.
		limit = min(limit, int64(min(g.args.MaxBodyValueBytes, maxValueFetch))*4+1024)
	}
	out := map[string]any{}
	for _, p := range parts {
		if g.values <= 0 {
			out[p.Section] = map[string]any{"value": "", "isEncodingProblem": false, "isTruncated": p.Size > 0}
			continue
		}
		max := g.args.MaxBodyValueBytes
		if max <= 0 || int64(max) > g.values {
			max = int(g.values)
		}
		v, problem, truncated, err := g.content(e, p, max, min(limit, g.values*4+1024))
		if err != nil {
			return nil, err
		}
		g.values -= int64(len(v))
		out[p.Section] = map[string]any{"value": v, "isEncodingProblem": problem, "isTruncated": truncated}
	}
	return out, nil
}
