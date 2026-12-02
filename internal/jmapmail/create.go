package jmapmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

// Creating a message from JMAP properties (RFC 8621, section 4.6): the
// header from the address, subject and date properties, the body from
// bodyStructure, or from textBody, htmlBody and attachments, with the text
// of each part in bodyValues and the content of others from blobs. The
// message is built as MIME and appended to its folder, as Email/import
// does.

// createProps are the properties a client may give when creating a
// message. Any "header:" property may be given as well.
var createProps = []string{
	"mailboxIds", "keywords", "receivedAt",
	"messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo",
	"subject", "sentAt", "bodyStructure", "bodyValues", "textBody", "htmlBody", "attachments",
}

// bodyPart is an EmailBodyPart as a client gives it.
type bodyPart struct {
	PartID      string      `json:"partId"`
	BlobID      string      `json:"blobId"`
	Type        string      `json:"type"`
	Charset     string      `json:"charset"`
	Disposition string      `json:"disposition"`
	Name        string      `json:"name"`
	CID         string      `json:"cid"`
	Language    []string    `json:"language"`
	Location    string      `json:"location"`
	SubParts    []*bodyPart `json:"subParts"`
	Headers     []any       `json:"headers"`
}

type emailAddress struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type emailCreate struct {
	MailboxIDs    map[string]bool      `json:"mailboxIds"`
	Keywords      map[string]bool      `json:"keywords"`
	ReceivedAt    *string              `json:"receivedAt"`
	MessageID     []string             `json:"messageId"`
	InReplyTo     []string             `json:"inReplyTo"`
	References    []string             `json:"references"`
	Sender        []emailAddress       `json:"sender"`
	From          []emailAddress       `json:"from"`
	To            []emailAddress       `json:"to"`
	Cc            []emailAddress       `json:"cc"`
	Bcc           []emailAddress       `json:"bcc"`
	ReplyTo       []emailAddress       `json:"replyTo"`
	Subject       *string              `json:"subject"`
	SentAt        *string              `json:"sentAt"`
	BodyStructure *bodyPart            `json:"bodyStructure"`
	BodyValues    map[string]bodyValue `json:"bodyValues"`
	TextBody      []*bodyPart          `json:"textBody"`
	HTMLBody      []*bodyPart          `json:"htmlBody"`
	Attachments   []*bodyPart          `json:"attachments"`
}

type bodyValue struct {
	Value string `json:"value"`
}

// buildError is a problem with what the client gave, for one property.
type buildError struct {
	property, description string
}

func (e *buildError) Error() string { return e.description }

func badProperty(property, format string, args ...any) error {
	return &buildError{property: property, description: fmt.Sprintf(format, args...)}
}

// createEmail builds one message and adds it to its folder.
func createEmail(ctx context.Context, src *Source, boxes map[string]store.Mailbox, raw json.RawMessage, maxSize int64) (map[string]any, *jmap.SetError, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, &jmap.SetError{Type: "invalidProperties", Description: "an Email is an object"}, nil
	}
	var custom []string
	for name := range fields {
		if strings.HasPrefix(name, "header:") {
			custom = append(custom, name)
		} else if !slices.Contains(createProps, name) {
			return nil, jmap.InvalidProperty(name, "%s cannot be set when creating a message", name), nil
		}
	}
	slices.Sort(custom)
	var e emailCreate
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, &jmap.SetError{Type: "invalidProperties", Description: "a property has the wrong type"}, nil
	}

	if len(e.MailboxIDs) != 1 {
		return nil, jmap.InvalidProperty("mailboxIds", "a message is created in exactly one mailbox here"), nil
	}
	var box store.Mailbox
	for id, on := range e.MailboxIDs {
		b, ok := boxes[id]
		if !on || !ok || !b.Selectable {
			return nil, jmap.InvalidProperty("mailboxIds", "there is no mailbox %q to put a message in", id), nil
		}
		box = b
	}
	kw := map[string]bool{}
	for k, on := range e.Keywords {
		if !on || !store.ValidKeyword(k) {
			return nil, jmap.InvalidProperty("keywords", "%q is not a valid keyword", k), nil
		}
		kw[strings.ToLower(k)] = true
	}
	var received time.Time
	if e.ReceivedAt != nil {
		t, err := time.Parse(time.RFC3339, *e.ReceivedAt)
		if err != nil {
			return nil, jmap.InvalidProperty("receivedAt", "receivedAt must be a UTCDate"), nil
		}
		received = t.UTC()
	}

	data, messageID, err := buildMessage(ctx, src, &e, fields, custom, maxSize)
	var be *buildError
	if errors.As(err, &be) {
		return nil, jmap.InvalidProperty(be.property, "%s", be.description), nil
	}
	if errors.Is(err, errNoBlob) {
		return nil, &jmap.SetError{Type: "blobNotFound", Description: "a part's blobId names no blob"}, nil
	}
	if errors.Is(err, errTooLarge) {
		return nil, &jmap.SetError{Type: "tooLarge", Description: fmt.Sprintf("the message would be more than the %d bytes allowed", maxSize)}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return addMessage(ctx, src, box, kw, received, data, messageID)
}

// errTooLarge is what writing a message ends in once it is larger than a
// message may be.
var errTooLarge = errors.New("the message is too large")

// capped passes on what is written to it until that comes to more than a
// number of bytes, and refuses the rest. A message is put together from
// parts the client names, and it may name a large one any number of times:
// the size is held to as the message is built, not looked at afterwards.
type capped struct {
	w    io.Writer
	left int64
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		return 0, errTooLarge
	}
	c.left -= int64(len(p))
	return c.w.Write(p)
}

// buildMessage writes the message as MIME, and returns it with its
// Message-ID. A message that would be larger than maxSize is errTooLarge.
func buildMessage(ctx context.Context, src *Source, e *emailCreate, fields map[string]json.RawMessage, custom []string, maxSize int64) ([]byte, string, error) {
	var h gomail.Header
	h.Set("MIME-Version", "1.0")
	sent := time.Now()
	if e.SentAt != nil {
		t, err := time.Parse(time.RFC3339, *e.SentAt)
		if err != nil {
			return nil, "", badProperty("sentAt", "sentAt must be a Date")
		}
		sent = t
	}
	h.SetDate(sent)
	for _, a := range []struct {
		field, prop string
		list        []emailAddress
	}{
		{"From", "from", e.From}, {"Sender", "sender", e.Sender}, {"Reply-To", "replyTo", e.ReplyTo},
		{"To", "to", e.To}, {"Cc", "cc", e.Cc}, {"Bcc", "bcc", e.Bcc},
	} {
		if len(a.list) == 0 {
			continue
		}
		list := make([]*gomail.Address, len(a.list))
		for i, addr := range a.list {
			if _, err := mail.ParseAddress("<" + addr.Email + ">"); err != nil || strings.ContainsAny(addr.Name, "\r\n") {
				return nil, "", badProperty(a.prop, "%q is not an address", addr.Email)
			}
			list[i] = &gomail.Address{Name: addr.Name, Address: addr.Email}
		}
		h.SetAddressList(a.field, list)
	}
	if e.Subject != nil {
		if strings.ContainsAny(*e.Subject, "\r\n") {
			return nil, "", badProperty("subject", "a subject is one line")
		}
		h.SetSubject(*e.Subject)
	}
	for _, ids := range []struct {
		field, prop string
		list        []string
	}{{"In-Reply-To", "inReplyTo", e.InReplyTo}, {"References", "references", e.References}} {
		if len(ids.list) == 0 {
			continue
		}
		var out []string
		for _, id := range ids.list {
			if !validMsgID(id) {
				return nil, "", badProperty(ids.prop, "%q is not a message id", id)
			}
			out = append(out, "<"+id+">")
		}
		h.Set(ids.field, strings.Join(out, " "))
	}
	messageID := ""
	switch len(e.MessageID) {
	case 0:
		host := "kittiwake.invalid"
		if len(e.From) > 0 {
			if _, domain, ok := strings.Cut(e.From[0].Email, "@"); ok && domain != "" {
				host = domain
			}
		}
		if err := h.GenerateMessageIDWithHostname(host); err != nil {
			return nil, "", err
		}
		messageID, _ = h.MessageID()
	case 1:
		if !validMsgID(e.MessageID[0]) {
			return nil, "", badProperty("messageId", "%q is not a message id", e.MessageID[0])
		}
		messageID = e.MessageID[0]
		h.Set("Message-ID", "<"+messageID+">")
	default:
		return nil, "", badProperty("messageId", "a message has one Message-ID")
	}
	for _, name := range custom {
		if err := customHeader(&h, name, fields[name]); err != nil {
			return nil, "", err
		}
	}

	root, err := bodyTree(e, fields)
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	b := &builder{ctx: ctx, src: src, values: e.BodyValues}
	if err := b.write(&capped{w: &buf, left: maxSize}, &h.Header, root); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), messageID, nil
}

// validMsgID reports whether id can stand between angle brackets as a
// message id: an @, and no space, bracket or line break.
func validMsgID(id string) bool {
	return strings.Contains(id, "@") && !strings.ContainsAny(id, " \t\r\n<>")
}

// customHeader adds a header field given as "header:Name" (the value as it
// is to appear) or "header:Name:asText" (text to encode).
func customHeader(h *gomail.Header, prop string, raw json.RawMessage) error {
	parts := strings.Split(strings.TrimPrefix(prop, "header:"), ":")
	name := parts[0]
	form := ""
	if len(parts) > 1 {
		form = parts[1]
	}
	if name == "" || len(parts) > 2 || form != "" && form != "asText" {
		return badProperty(prop, "only header:Name and header:Name:asText can be set")
	}
	// What a field's name may be made of (RFC 5322, 2.2): printable ASCII
	// without the colon, which cannot be in it here.
	for i := 0; i < len(name); i++ {
		if name[i] < '!' || name[i] > '~' {
			return badProperty(prop, "the name of a header field is letters, digits and signs, without spaces")
		}
	}
	switch strings.ToLower(name) {
	case "content-type", "content-transfer-encoding", "mime-version":
		return badProperty(prop, "%s is set by the server", name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return badProperty(prop, "%s must be a string", prop)
	}
	if form == "asText" {
		if strings.ContainsAny(value, "\r\n") {
			return badProperty(prop, "text for a header field is one line")
		}
		h.SetText(name, value)
		return nil
	}
	// The raw form may fold, but every line break must be followed by
	// white space, or it would start a field of its own. The field is
	// handed on unfolded, as one line: the message is folded again where
	// it is written, and the line breaks are no part of the value.
	var unfolded strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\r' || value[i] == '\n' {
			if !strings.HasPrefix(value[i:], "\r\n") || i+2 >= len(value) || (value[i+2] != ' ' && value[i+2] != '\t') {
				return badProperty(prop, "a line break in a header field must be CRLF followed by white space")
			}
			i++
			continue
		}
		unfolded.WriteByte(value[i])
	}
	h.Add(name, strings.TrimLeft(unfolded.String(), " "))
	return nil
}

// bodyTree returns the message's body as a tree of parts: bodyStructure
// as given, or one put together from textBody, htmlBody and attachments.
func bodyTree(e *emailCreate, fields map[string]json.RawMessage) (*bodyPart, error) {
	_, hasText := fields["textBody"]
	_, hasHTML := fields["htmlBody"]
	_, hasAttachments := fields["attachments"]
	if e.BodyStructure != nil {
		if hasText || hasHTML || hasAttachments {
			return nil, badProperty("bodyStructure", "bodyStructure cannot be given with textBody, htmlBody or attachments")
		}
		return e.BodyStructure, nil
	}
	for _, list := range []struct {
		name  string
		parts []*bodyPart
	}{{"textBody", e.TextBody}, {"htmlBody", e.HTMLBody}, {"attachments", e.Attachments}} {
		if slices.Contains(list.parts, nil) {
			return nil, badProperty(list.name, "a body part is an object, not null")
		}
	}
	if len(e.TextBody) > 1 || len(e.HTMLBody) > 1 {
		return nil, badProperty("textBody", "textBody and htmlBody hold one part each")
	}
	var text, html *bodyPart
	if len(e.TextBody) == 1 {
		text = e.TextBody[0]
		if text.Type == "" {
			text.Type = "text/plain"
		}
		if text.Type != "text/plain" {
			return nil, badProperty("textBody", "textBody is a text/plain part")
		}
	}
	if len(e.HTMLBody) == 1 {
		html = e.HTMLBody[0]
		if html.Type == "" {
			html.Type = "text/html"
		}
		if html.Type != "text/html" {
			return nil, badProperty("htmlBody", "htmlBody is a text/html part")
		}
	}
	var body *bodyPart
	switch {
	case text != nil && html != nil:
		body = &bodyPart{Type: "multipart/alternative", SubParts: []*bodyPart{text, html}}
	case text != nil:
		body = text
	case html != nil:
		body = html
	}
	if len(e.Attachments) == 0 {
		if body == nil {
			return &bodyPart{Type: "text/plain", PartID: emptyPart}, nil
		}
		return body, nil
	}
	mixed := &bodyPart{Type: "multipart/mixed"}
	if body != nil {
		mixed.SubParts = append(mixed.SubParts, body)
	}
	mixed.SubParts = append(mixed.SubParts, e.Attachments...)
	return mixed, nil
}

// builder writes a tree of parts as MIME.
type builder struct {
	ctx    context.Context
	src    *Source
	values map[string]bodyValue
	used   map[string]bool // bodyValues used, by partId
	depth  int
}

// maxDepth bounds how deep parts may nest.
const maxDepth = 10

// write writes part p as a whole message to w, with the header fields in
// top before its own.
func (b *builder) write(w io.Writer, top *message.Header, p *bodyPart) error {
	h := top.Copy()
	if err := b.header(&h, p); err != nil {
		return err
	}
	mw, err := message.CreateWriter(w, h)
	if err != nil {
		return err
	}
	return b.body(mw, p)
}

// part writes p as a part of the multipart entity parent.
func (b *builder) part(parent *message.Writer, p *bodyPart) error {
	var h message.Header
	if err := b.header(&h, p); err != nil {
		return err
	}
	pw, err := parent.CreatePart(h)
	if err != nil {
		return err
	}
	return b.body(pw, p)
}

// header sets the fields that describe part p.
func (b *builder) header(h *message.Header, p *bodyPart) error {
	if p == nil {
		return badProperty("bodyStructure", "a body part is an object, not null")
	}
	if len(p.Headers) > 0 {
		return badProperty("bodyStructure", "a part's headers cannot be set; give its properties instead")
	}
	typ := strings.ToLower(p.Type)
	switch {
	case typ == "" && p.PartID != "":
		typ = "text/plain"
	case typ == "" && p.BlobID != "":
		typ = "application/octet-stream"
	}
	mt, _, err := mime.ParseMediaType(typ)
	if err != nil || mt != typ || !strings.Contains(typ, "/") {
		return badProperty("bodyStructure", "%q is not a media type", p.Type)
	}
	params := map[string]string{}
	multipart := strings.HasPrefix(typ, "multipart/")
	switch {
	case multipart:
		if p.PartID != "" || p.BlobID != "" || len(p.SubParts) == 0 {
			return badProperty("bodyStructure", "a multipart part has subParts and nothing else")
		}
	case len(p.SubParts) > 0:
		return badProperty("bodyStructure", "only a multipart part has subParts")
	case p.PartID != "" && p.BlobID != "", p.PartID == "" && p.BlobID == "":
		return badProperty("bodyStructure", "a part has either a partId or a blobId")
	case p.PartID != "":
		if !strings.HasPrefix(typ, "text/") {
			return badProperty("bodyStructure", "a part with its text in bodyValues is a text part")
		}
		// bodyValues are JSON strings, so the text is Unicode, written as
		// UTF-8 whatever charset was asked for.
		params["charset"] = "utf-8"
		h.Set("Content-Transfer-Encoding", "quoted-printable")
	default:
		switch cs := strings.ToLower(p.Charset); cs {
		case "utf-8", "us-ascii":
			params["charset"] = cs
		}
		if !strings.HasPrefix(typ, "message/") {
			h.Set("Content-Transfer-Encoding", "base64")
		}
	}
	if p.Name != "" && !multipart {
		params["name"] = p.Name
	}
	h.SetContentType(typ, params)

	disposition := strings.ToLower(p.Disposition)
	if disposition == "" && p.Name != "" && p.BlobID != "" {
		disposition = "attachment"
	}
	if disposition != "" {
		if disposition != "attachment" && disposition != "inline" {
			return badProperty("bodyStructure", "%q is not a disposition", p.Disposition)
		}
		dp := map[string]string{}
		if p.Name != "" {
			dp["filename"] = p.Name
		}
		h.SetContentDisposition(disposition, dp)
	}
	for _, v := range append(append([]string{p.CID, p.Location, p.Name}, p.Language...), p.Charset) {
		if strings.ContainsAny(v, "\r\n") {
			return badProperty("bodyStructure", "a part's properties are one line each")
		}
	}
	if p.CID != "" {
		if strings.ContainsAny(p.CID, " <>") {
			return badProperty("bodyStructure", "%q is not a content id", p.CID)
		}
		h.Set("Content-ID", "<"+p.CID+">")
	}
	if len(p.Language) > 0 {
		h.Set("Content-Language", strings.Join(p.Language, ", "))
	}
	if p.Location != "" {
		h.Set("Content-Location", p.Location)
	}
	return nil
}

// body writes part p's content to w, which has its header already.
func (b *builder) body(w *message.Writer, p *bodyPart) error {
	if b.depth++; b.depth > maxDepth {
		return badProperty("bodyStructure", "parts are nested too deep")
	}
	defer func() { b.depth-- }()
	switch {
	case len(p.SubParts) > 0:
		for _, sub := range p.SubParts {
			if err := b.part(w, sub); err != nil {
				return err
			}
		}
	case p.PartID == emptyPart:
	case p.PartID != "":
		v, ok := b.values[p.PartID]
		if !ok {
			return badProperty("bodyValues", "there is no value for part %q", p.PartID)
		}
		if b.used == nil {
			b.used = map[string]bool{}
		}
		b.used[p.PartID] = true
		text := strings.ReplaceAll(strings.ReplaceAll(v.Value, "\r\n", "\n"), "\n", "\r\n")
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
	default:
		r, err := openBlob(b.ctx, b.src, p.BlobID)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, r)
		if cerr := r.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return w.Close()
}

// emptyPart stands for the empty text of a message created with no body.
const emptyPart = "\x00empty"

// addMessage appends a message to a folder, syncs the folder, and returns
// the new message as Email/import and Email/set report it.
func addMessage(ctx context.Context, src *Source, box store.Mailbox, kw map[string]bool, received time.Time, data []byte, messageID string) (map[string]any, *jmap.SetError, error) {
	flags := make([]string, 0, len(kw))
	for k := range kw {
		flags = append(flags, imapFlag(k))
	}
	slices.Sort(flags)
	added, err := src.Writer.Append(ctx, box.Name, flags, received, data)
	if errors.Is(err, imapread.ErrNoFolder) {
		if src.Changed != nil {
			src.Changed(box.Name)
		}
		return nil, jmap.InvalidProperty("mailboxIds", "the mailbox is no longer on the mail server"), nil
	}
	if serr := refused(err, "take the message"); serr != nil {
		return nil, serr, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if src.SyncFolders == nil {
		return nil, nil, errors.New("the account cannot sync a folder on request")
	}
	if err := src.SyncFolders(ctx, box.Name); err != nil {
		return nil, nil, err
	}

	id := ""
	if added.UID != 0 {
		synced, uids, err := src.Index.Folder(ctx, box.Name)
		if err != nil {
			return nil, nil, err
		}
		// The UID counts only under the UIDVALIDITY given with it: if the
		// folder has been renumbered since, another message may have it.
		if m, ok := uids[added.UID]; ok && synced != nil && synced.UIDValidity == added.UIDValidity {
			id = m.ID
		}
	}
	if id == "" && messageID != "" {
		found, ok, err := src.Index.FindMessage(ctx, box.ID, messageID, int64(len(data)))
		if err != nil {
			return nil, nil, err
		}
		if ok {
			id = found
		}
	}
	if id == "" {
		// Added, but where is unknown: the server gave no UID and the
		// message has no Message-ID to find it by. It shows up as new.
		return nil, &jmap.SetError{Type: "serverFail", Description: "the message was added, but the server did not say where; it will show up as a new message"}, nil
	}
	got, _, err := src.Index.Emails(ctx, []string{id})
	if err != nil || len(got) != 1 {
		return nil, nil, fmt.Errorf("a message just added is not in the index: %w", err)
	}
	return map[string]any{"id": id, "blobId": messageBlob(id), "threadId": got[0].ThreadID, "size": got[0].Size}, nil, nil
}
