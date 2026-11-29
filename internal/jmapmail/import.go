package jmapmail

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

// An uploaded blob's id starts with "u", which no message or part blob
// does (see blob.go).

// upload serves POST /jmap/upload/{account}/ (RFC 8620, section 6.1): it
// keeps the body, sealed in the index, for a day.
func upload(limits jmap.Limits) jmap.Handler {
	uploads := make(chan struct{}, max(limits.MaxConcurrentUpload, 1)) // how many are read at once
	return func(w http.ResponseWriter, r *http.Request, u *jmap.User) {
		a, ok := u.Account(r.PathValue("account"))
		if !ok {
			http.Error(w, "no such account", http.StatusNotFound)
			return
		}
		src := source(a)
		if src == nil || src.Writer == nil {
			http.Error(w, "the account is read-only", http.StatusForbidden)
			return
		}
		select {
		case uploads <- struct{}{}:
			defer func() { <-uploads }()
		case <-r.Context().Done():
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limits.MaxSizeUpload))
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			limitProblem(w, "maxSizeUpload", fmt.Sprintf("an upload may be at most %d bytes", limits.MaxSizeUpload))
			return
		case err != nil:
			return // the client went away
		}
		typ := r.Header.Get("Content-Type")
		if mt, params, err := mime.ParseMediaType(typ); err == nil {
			typ = mime.FormatMediaType(mt, params)
		} else {
			typ = "application/octet-stream"
		}
		id, err := src.Index.AddUpload(r.Context(), typ, data)
		if errors.Is(err, store.ErrUploadsFull) {
			limitProblem(w, "maxSizeUpload", err.Error())
			return
		}
		if err != nil {
			http.Error(w, "the upload could not be kept", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"accountId": a.ID(), "blobId": id, "type": typ, "size": len(data)})
	}
}

// limitProblem answers with a request-level limit error (RFC 8620, 3.6.1).
func limitProblem(w http.ResponseWriter, limit, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	json.NewEncoder(w).Encode(map[string]any{
		"type": "urn:ietf:params:jmap:error:limit", "status": http.StatusRequestEntityTooLarge, "limit": limit, "detail": detail,
	})
}

// emailImport is Email/import (RFC 8621, section 4.8): uploaded messages
// added to a folder, with keywords and a received date.
func emailImport(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args struct {
		AccountID string                     `json:"accountId"`
		IfInState *string                    `json:"ifInState"`
		Emails    map[string]json.RawMessage `json:"emails"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if src.Writer == nil {
		return nil, readOnly
	}
	if len(args.Emails) > limits.MaxObjectsInSet {
		return nil, &jmap.MethodError{Type: "requestTooLarge"}
	}
	oldState, err := src.Index.State(ctx, store.TypeEmail)
	if err != nil {
		return nil, err
	}
	if args.IfInState != nil && *args.IfInState != oldState {
		return nil, &jmap.MethodError{Type: "stateMismatch"}
	}
	boxes, _, _, err := src.Index.Mailboxes(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.Mailbox, len(boxes))
	for _, b := range boxes {
		byID[b.ID] = b
	}

	created := map[string]any{}
	notCreated := map[string]*setError{}
	for _, cid := range slices.Sorted(maps.Keys(args.Emails)) {
		obj, serr, err := importOne(ctx, src, byID, args.Emails[cid])
		if err != nil {
			return nil, fromServer(err)
		}
		if serr != nil {
			notCreated[cid] = serr
			continue
		}
		created[cid] = obj
		c.Created(cid, obj["id"].(string))
	}
	newState, err := src.Index.State(ctx, store.TypeEmail)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accountId":  args.AccountID,
		"oldState":   oldState,
		"newState":   newState,
		"created":    nullIfEmpty(created),
		"notCreated": nullIfEmpty(notCreated),
	}, nil
}

// importOne adds one message to its folder and returns it as Email/import
// reports it.
func importOne(ctx context.Context, src *Source, boxes map[string]store.Mailbox, raw json.RawMessage) (map[string]any, *setError, error) {
	var e struct {
		BlobID     string          `json:"blobId"`
		MailboxIDs map[string]bool `json:"mailboxIds"`
		Keywords   map[string]bool `json:"keywords"`
		ReceivedAt *string         `json:"receivedAt"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, &setError{Type: "invalidProperties", Description: "an EmailImport is an object with blobId, mailboxIds, keywords and receivedAt"}, nil
	}
	if len(e.MailboxIDs) != 1 {
		return nil, invalidProperty("mailboxIds", "a message is imported into exactly one mailbox here"), nil
	}
	var box store.Mailbox
	for id, on := range e.MailboxIDs {
		b, ok := boxes[id]
		if !on || !ok || !b.Selectable {
			return nil, invalidProperty("mailboxIds", "there is no mailbox %q to put a message in", id), nil
		}
		box = b
	}
	kw := map[string]bool{}
	for k, on := range e.Keywords {
		if !on || !validKeyword(k) {
			return nil, invalidProperty("keywords", "%q is not a valid keyword", k), nil
		}
		kw[strings.ToLower(k)] = true
	}
	var received time.Time
	if e.ReceivedAt != nil {
		t, err := time.Parse(time.RFC3339, *e.ReceivedAt)
		if err != nil {
			return nil, invalidProperty("receivedAt", "receivedAt must be a UTCDate"), nil
		}
		received = t.UTC()
	}

	up, err := src.Index.Upload(ctx, e.BlobID)
	if errors.Is(err, store.ErrNoUpload) {
		return nil, &setError{Type: "blobNotFound", Description: "no upload with that id; uploads are kept for a day"}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	messageID, ok := checkMessage(up.Data)
	if !ok {
		return nil, &setError{Type: "invalidEmail", Description: "the blob is not a message: it has no header, or no blank line after it"}, nil
	}

	flags := make([]string, 0, len(kw))
	for k := range kw {
		flags = append(flags, imapFlag(k))
	}
	slices.Sort(flags)
	added, err := src.Writer.Append(ctx, box.Name, flags, received, int64(len(up.Data)), bytes.NewReader(up.Data))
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
		_, uids, err := src.Index.Folder(ctx, box.Name)
		if err != nil {
			return nil, nil, err
		}
		if m, ok := uids[added.UID]; ok {
			id = m.ID
		}
	}
	if id == "" && messageID != "" {
		found, ok, err := src.Index.FindMessage(ctx, box.ID, messageID, int64(len(up.Data)))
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
		return nil, &setError{Type: "serverFail", Description: "the message was added, but the server did not say where; it will show up as a new message"}, nil
	}
	got, _, err := src.Index.Emails(ctx, []string{id})
	if err != nil || len(got) != 1 {
		return nil, nil, fmt.Errorf("an imported message is not in the index: %w", err)
	}
	return map[string]any{"id": id, "blobId": messageBlob(id), "threadId": got[0].ThreadID, "size": got[0].Size}, nil, nil
}

// checkMessage reports whether data looks like a message: a header that
// can be read, ending in a blank line. It returns the Message-ID, if any.
func checkMessage(data []byte) (string, bool) {
	r := textproto.NewReader(bufio.NewReader(bytes.NewReader(data)))
	h, err := r.ReadMIMEHeader()
	if err != nil || len(h) == 0 {
		return "", false
	}
	return strings.TrimSpace(h.Get("Message-Id")), true
}
