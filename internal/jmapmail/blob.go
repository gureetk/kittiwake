package jmapmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

// A blob is a message or one of its parts, and its id says which: "M" and
// the message's id for the whole message as stored, or "P", the message's
// id, "_" and the part's section with hyphens for dots, for a part's
// content with its transfer encoding taken off. A message never changes,
// so neither does a blob.

func messageBlob(emailID string) string { return "M" + emailID }

func partBlob(emailID, section string) string {
	return "P" + emailID + "_" + strings.ReplaceAll(section, ".", "-")
}

// parseBlob reads a blob id: the message's id, and the part's section or
// empty for the whole message.
func parseBlob(blob string) (emailID, section string, ok bool) {
	switch {
	case strings.HasPrefix(blob, "M") && len(blob) > 1:
		return blob[1:], "", true
	case strings.HasPrefix(blob, "P"):
		id, sec, found := strings.Cut(blob[1:], "_")
		section = strings.ReplaceAll(sec, "-", ".")
		if _, valid := sectionPath(section); !found || id == "" || !valid {
			return "", "", false
		}
		return id, section, true
	}
	return "", "", false
}

// errNoBlob is what openBlob reports for a blob that is not there.
var errNoBlob = errors.New("no such blob")

// openBlob opens a blob's content: an upload, a whole message as stored,
// or a part with its transfer encoding taken off.
func openBlob(ctx context.Context, src *Source, blob string) (io.ReadCloser, error) {
	if strings.HasPrefix(blob, "u") {
		up, err := src.Index.Upload(ctx, blob)
		if errors.Is(err, store.ErrNoUpload) {
			return nil, errNoBlob
		}
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(up.Data)), nil
	}
	emailID, section, ok := parseBlob(blob)
	if !ok {
		return nil, errNoBlob
	}
	emails, _, err := src.Index.Emails(ctx, []string{emailID})
	if err != nil {
		return nil, err
	}
	if len(emails) != 1 {
		return nil, errNoBlob
	}
	e := emails[0]
	boxes, err := src.Index.Mailboxes(ctx)
	if err != nil {
		return nil, err
	}
	var box *store.Mailbox
	for i := range boxes {
		if boxes[i].ID == e.MailboxID {
			box = &boxes[i]
		}
	}
	if box == nil {
		return nil, errNoBlob
	}

	s := imapread.Section{}
	encoding := ""
	if section != "" {
		g := &getter{ctx: ctx, src: src, boxes: map[string]store.Mailbox{box.ID: *box}}
		sum, err := g.summary(e)
		if err != nil {
			return nil, err
		}
		p := sum.Structure.find(section)
		if p == nil {
			return nil, errNoBlob
		}
		s.Part, _ = sectionPath(section)
		encoding = p.Encoding
	}
	body, err := src.Reader.Open(ctx, box.Name, box.UIDValidity, e.UID, s)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{decodeTransfer(encoding, body), body}, nil
}

// download serves GET /jmap/download/{account}/{blob}/{name}?type= (RFC
// 8620, section 6.2).
func download(w http.ResponseWriter, r *http.Request, u *jmap.User) {
	a, ok := u.Account(r.PathValue("account"))
	if !ok {
		http.Error(w, "no such account", http.StatusNotFound)
		return
	}
	src := source(a)
	if src == nil {
		http.Error(w, "no such blob", http.StatusNotFound)
		return
	}
	body, err := openBlob(r.Context(), src, r.PathValue("blob"))
	if errors.Is(err, errNoBlob) {
		http.Error(w, "no such blob", http.StatusNotFound)
		return
	}
	if err != nil {
		blobError(w, src, err)
		return
	}
	defer body.Close()

	// The client says what type to label the download with. It is checked
	// to be a type, and a type that a browser could run is not given.
	contentType := "application/octet-stream"
	if t := r.URL.Query().Get("type"); t != "" {
		if mt, params, err := mime.ParseMediaType(t); err == nil && !strings.Contains(mt, "html") && !strings.Contains(mt, "javascript") && !strings.Contains(mt, "xml") {
			contentType = mime.FormatMediaType(mt, params)
		}
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", contentDisposition(r.PathValue("name")))
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	_, err = io.Copy(w, body)
	if err == nil {
		err = body.Close()
	}
	if err != nil {
		// The client went away, or the mail server did, or its answer did
		// not end as it should have. Ending the answer as usual would pass
		// off what was sent as the whole of the content, so the connection
		// is broken off instead.
		panic(http.ErrAbortHandler)
	}
}

// blobError answers a download that the mail server could not serve.
func blobError(w http.ResponseWriter, src *Source, err error) {
	switch {
	case errors.Is(err, errGone), errors.Is(err, imapread.ErrNoMessage), errors.Is(err, imapread.ErrRenumbered), errors.Is(err, imapread.ErrNoFolder):
		if src.Stale != nil {
			src.Stale()
		}
		http.Error(w, "no such blob", http.StatusNotFound)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"type": "serverUnavailable"})
	}
}
