package imapread

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/gureetk/kittiwake/internal/imapconn"
)

// maxHeaderSize bounds the header fields read for one message. Real ones
// are a few kilobytes; anything past this is cut off.
const maxHeaderSize = 256 << 10

// ErrRenumbered is returned when a folder's UIDVALIDITY is not the one the
// caller expected: the server has renumbered the folder, and the UIDs the
// caller has refer to nothing.
var ErrRenumbered = errors.New("the server renumbered the folder")

// ErrNoFolder is returned for a folder that does not exist on the server.
var ErrNoFolder = errors.New("the folder does not exist on the server")

// errContent replaces an error from the IMAP library raised while it was
// reading mail content. Its own account of what went wrong may quote a
// piece of what it read, and mail content has no place in an error.
var errContent = errors.New("the connection failed while reading a message")

// Folder is a folder as the server lists it.
type Folder struct {
	Name      string // the full name, decoded
	Delimiter string // the hierarchy separator, or empty

	// Subscribed is true for a folder the user subscribed to. A server
	// that cannot say counts every folder as subscribed.
	Subscribed bool

	// Selectable is false for a folder that only holds other folders.
	Selectable bool

	// SpecialUse is the folder's special-use attribute (RFC 6154), such as
	// `\Sent`, or empty.
	SpecialUse string
}

// specialUses are the attributes that mark a folder's purpose.
var specialUses = []imap.MailboxAttr{
	imap.MailboxAttrAll, imap.MailboxAttrArchive, imap.MailboxAttrDrafts, imap.MailboxAttrFlagged,
	imap.MailboxAttrJunk, imap.MailboxAttrSent, imap.MailboxAttrTrash, imap.MailboxAttr(`\Important`),
}

// Folders lists every folder.
func (r *Reader) Folders(ctx context.Context) ([]Folder, error) {
	var folders []Folder
	err := r.with(ctx, func(c *conn) error {
		var opts *imap.ListOptions
		extended := c.caps.Has(imap.CapListExtended) || c.caps.Has(imap.CapIMAP4rev2)
		if extended {
			// SPECIAL-USE is a return option of RFC 6154 only, not of
			// IMAP4rev2 (RFC 9051), whose servers must answer an option they
			// do not know with BAD. They send the attributes unasked.
			opts = &imap.ListOptions{ReturnSubscribed: true, ReturnSpecialUse: c.caps.Has(imap.CapSpecialUse)}
		}
		var list []*imap.ListData
		err := c.Do("listing the folders", func() (err error) {
			list, err = c.Client.List("", "*", opts).Collect()
			return err
		})
		if err != nil {
			return err
		}
		folders = make([]Folder, 0, len(list))
		for _, l := range list {
			f := Folder{Name: l.Mailbox, Selectable: true, Subscribed: !extended}
			if l.Delim != 0 {
				f.Delimiter = string(l.Delim)
			}
			if strings.EqualFold(f.Name, "INBOX") {
				f.Name = "INBOX"
			}
			for _, a := range l.Attrs {
				switch {
				case strings.EqualFold(string(a), string(imap.MailboxAttrNoSelect)),
					strings.EqualFold(string(a), string(imap.MailboxAttrNonExistent)):
					f.Selectable = false
				case strings.EqualFold(string(a), string(imap.MailboxAttrSubscribed)):
					f.Subscribed = true
				case f.SpecialUse == "":
					for _, use := range specialUses {
						if strings.EqualFold(string(a), string(use)) {
							f.SpecialUse = string(use)
						}
					}
				}
			}
			if !slices.ContainsFunc(folders, func(o Folder) bool { return o.Name == f.Name }) {
				folders = append(folders, f)
			}
		}
		return nil
	})
	return folders, err
}

// Status is what the server says about a folder without opening it.
type Status struct {
	Messages    uint32
	Unseen      uint32
	UIDNext     uint32
	UIDValidity uint32

	// HighestModSeq is zero on a server without CONDSTORE.
	HighestModSeq uint64
}

// Statuses asks about each of the given folders. A folder that has gone
// since it was listed is left out of the answer.
func (r *Reader) Statuses(ctx context.Context, names []string) (map[string]Status, error) {
	out := make(map[string]Status, len(names))
	err := r.with(ctx, func(c *conn) error {
		opts := &imap.StatusOptions{NumMessages: true, NumUnseen: true, UIDNext: true, UIDValidity: true,
			HighestModSeq: c.caps.Has(imap.CapCondStore)}
		for _, name := range names {
			if _, done := out[name]; done {
				continue // asked again on a new connection
			}
			var data *imap.StatusData
			err := c.Do("asking about a folder", func() (err error) {
				data, err = c.Client.Status(name, opts).Wait()
				return err
			})
			if missing(err) {
				continue
			}
			if err != nil {
				return err
			}
			s := Status{UIDNext: uint32(data.UIDNext), UIDValidity: data.UIDValidity, HighestModSeq: data.HighestModSeq}
			if data.NumMessages != nil {
				s.Messages = *data.NumMessages
			}
			if data.NumUnseen != nil {
				s.Unseen = *data.NumUnseen
			}
			out[name] = s
		}
		return nil
	})
	return out, err
}

// missing reports whether err is the server saying a folder does not
// exist. Servers say so with NO, and most add the NONEXISTENT code.
func missing(err error) bool {
	var refused *imapconn.ServerError
	return errors.As(err, &refused) && refused.Kind == imap.StatusResponseTypeNo &&
		(refused.Code == imap.ResponseCodeNonExistent || refused.Code == "")
}

// Contents is what a folder holds: every message's UID and flags.
type Contents struct {
	UIDValidity   uint32
	UIDNext       uint32
	HighestModSeq uint64

	// Flags maps the UID of every message in the folder to its flags, as
	// the server writes them.
	Flags map[uint32][]string
}

// examine opens a folder read-only. If validity is not zero and the
// folder's UIDVALIDITY differs from it, examine returns ErrRenumbered.
//
// The connection remembers the folder it opened, for holds. Whatever it
// had open before is forgotten first: once EXAMINE is sent, the server
// has closed it, even if it then refuses to open the new one.
func (c *conn) examine(name string, validity uint32) (*imap.SelectData, error) {
	c.forget()
	var data *imap.SelectData
	err := c.Do("opening a folder", func() (err error) {
		data, err = c.Client.Select(name, &imap.SelectOptions{ReadOnly: true}).Wait()
		return err
	})
	if missing(err) {
		return nil, ErrNoFolder
	}
	if err != nil {
		return nil, err
	}
	if validity != 0 && data.UIDValidity != validity {
		return nil, ErrRenumbered
	}
	c.examined = examined{name: name, validity: data.UIDValidity, uidNext: uint32(data.UIDNext)}
	return data, nil
}

// Contents lists the messages in a folder with their flags.
func (r *Reader) Contents(ctx context.Context, name string) (*Contents, error) {
	var out *Contents
	err := r.with(ctx, func(c *conn) error {
		data, err := c.examine(name, 0)
		if err != nil {
			return err
		}
		// The server's count of messages is a hint for the size of the map
		// and no more: a server may say what it likes.
		out = &Contents{UIDValidity: data.UIDValidity, UIDNext: uint32(data.UIDNext), HighestModSeq: data.HighestModSeq,
			Flags: make(map[uint32][]string, min(data.NumMessages, 1<<16))}
		if data.NumMessages == 0 {
			return nil
		}
		var all imap.UIDSet
		all.AddRange(1, 0) // 1:*
		// A large folder takes a while to list; the time limit counts from
		// the last stretch of it to arrive.
		return c.DoMoving("listing the messages in a folder", func(more func(time.Duration)) error {
			cmd := c.Client.Fetch(all, &imap.FetchOptions{UID: true, Flags: true})
			for n := 1; ; n++ {
				msg := cmd.Next()
				if msg == nil {
					break
				}
				buf, err := msg.Collect()
				if err != nil {
					cmd.Close()
					return err
				}
				if buf.UID != 0 {
					out.Flags[uint32(buf.UID)] = flagStrings(buf.Flags)
				}
				if n%listStretch == 0 {
					more(r.commandTimeout)
				}
			}
			return cmd.Close()
		})
	})
	return out, err
}

// listStretch is how many messages of a folder's listing count as progress.
const listStretch = 500

func flagStrings(flags []imap.Flag) []string {
	out := make([]string, len(flags))
	for i, f := range flags {
		out[i] = string(f)
	}
	return out
}

// Header is what is read about a message to index it.
type Header struct {
	UID      uint32
	Flags    []string
	Received time.Time // INTERNALDATE
	Size     int64

	// Fields holds the header fields asked for, as they appear in the
	// message, ending with an empty line.
	Fields []byte
}

// Headers reads the flags, date, size and the given header fields of
// messages in a folder. Messages that are gone are left out. If validity is
// not zero, it is checked as for examine.
func (r *Reader) Headers(ctx context.Context, name string, validity uint32, uids []uint32, fields []string) ([]Header, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	var out []Header
	err := r.with(ctx, func(c *conn) error {
		out = out[:0]
		if _, err := c.examine(name, validity); err != nil {
			return err
		}
		var set imap.UIDSet
		for _, uid := range uids {
			set.AddNum(imap.UID(uid))
		}
		section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: fields, Peek: true}
		opts := &imap.FetchOptions{UID: true, Flags: true, InternalDate: true, RFC822Size: true, BodySection: []*imap.FetchItemBodySection{section}}
		return c.contentDo("reading message headers", func() error {
			cmd := c.Client.Fetch(set, opts)
			for {
				msg := cmd.Next()
				if msg == nil {
					break
				}
				h, err := readHeader(msg)
				if err != nil {
					cmd.Close()
					return err
				}
				if h.UID != 0 && slices.Contains(uids, h.UID) {
					out = append(out, h)
				}
			}
			return cmd.Close()
		})
	})
	return out, err
}

// readHeader reads one message's answer to Headers, item by item, so that a
// header that is far too long is cut off as it streams in.
func readHeader(msg *imapclient.FetchMessageData) (Header, error) {
	var h Header
	for {
		item := msg.Next()
		if item == nil {
			return h, nil
		}
		switch item := item.(type) {
		case imapclient.FetchItemDataUID:
			h.UID = uint32(item.UID)
		case imapclient.FetchItemDataFlags:
			h.Flags = flagStrings(item.Flags)
		case imapclient.FetchItemDataInternalDate:
			h.Received = item.Time
		case imapclient.FetchItemDataRFC822Size:
			h.Size = item.Size
		case imapclient.FetchItemDataBodySection:
			if item.Literal == nil {
				continue
			}
			data, err := io.ReadAll(io.LimitReader(item.Literal, maxHeaderSize))
			if err != nil {
				return h, err
			}
			if _, err := io.Copy(io.Discard, item.Literal); err != nil {
				return h, err
			}
			h.Fields = data
		}
	}
}

// Structure returns a message's MIME structure as the server describes it.
// It returns nil for a message that is gone.
//
// A structure never changes, so the folder is not opened again where the
// connection already has it open (see conn.holds).
func (r *Reader) Structure(ctx context.Context, name string, validity, uid uint32) (imap.BodyStructure, error) {
	var out imap.BodyStructure
	err := r.with(ctx, func(c *conn) error {
		reused := c.holds(name, validity, uid)
		if !reused {
			if _, err := c.examine(name, validity); err != nil {
				return err
			}
		}
		var err error
		out, err = c.structure(uid)
		if reused && recheck(out == nil, err) {
			if _, err := c.examine(name, validity); err != nil {
				return err
			}
			out, err = c.structure(uid)
		}
		return err
	})
	return out, err
}

// structure fetches a message's structure in the folder that is open, or
// nil if the server sends none.
func (c *conn) structure(uid uint32) (imap.BodyStructure, error) {
	var out imap.BodyStructure
	set := imap.UIDSetNum(imap.UID(uid))
	err := c.contentDo("reading a message's structure", func() error {
		msgs, err := c.Client.Fetch(set, &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}).Collect()
		if err != nil {
			return err
		}
		for _, m := range msgs {
			if uint32(m.UID) == uid {
				out = m.BodyStructure
			}
		}
		return nil
	})
	return out, err
}

// recheck reports whether a read on a folder that was not opened afresh
// has to be asked again on one that is: it found nothing, or the server
// refused it. Only an answer that the message is there is taken from a
// view that may be old. On a connection that has broken in the meantime,
// opening the folder fails, and the read is tried on a new connection as
// any other.
func recheck(nothing bool, err error) bool {
	if err == nil {
		return nothing
	}
	var refused *imapconn.ServerError
	return errors.As(err, &refused) && (refused.Kind == imap.StatusResponseTypeNo || refused.Kind == imap.StatusResponseTypeBad)
}

// Search returns the UIDs of the messages in a folder that match. If
// validity is not zero, it is checked as for examine.
func (r *Reader) Search(ctx context.Context, name string, validity uint32, criteria *imap.SearchCriteria) ([]uint32, error) {
	var out []uint32
	err := r.with(ctx, func(c *conn) error {
		if _, err := c.examine(name, validity); err != nil {
			return err
		}
		var data *imap.SearchData
		err := c.Do("searching a folder", func() (err error) {
			data, err = c.Client.UIDSearch(criteria, nil).Wait()
			return err
		})
		if err != nil {
			return err
		}
		out = out[:0]
		for _, uid := range data.AllUIDs() {
			out = append(out, uint32(uid))
		}
		return nil
	})
	return out, err
}

// contentDo is Do for an exchange that reads mail content. A failure in
// the client library is reported without its own wording; see errContent.
func (c *conn) contentDo(action string, fn func() error) error {
	err := c.Do(action, fn)
	var refused *imapconn.ServerError
	switch {
	case err == nil, errors.As(err, &refused), errors.Is(err, imapconn.ErrNoAnswer):
		return err
	default:
		return fmt.Errorf("%w while %s", errContent, action)
	}
}

// Quota is one limit the server sets on the mailbox (RFC 9208).
type Quota struct {
	// Root names the quota on the server.
	Root string

	// Resource is what it limits: "STORAGE", in units of 1024 octets,
	// "MESSAGE", a number of messages, or another the server names.
	Resource string

	Usage, Limit int64
}

// ErrNoQuota is returned by Quotas for a server without the QUOTA
// extension.
var ErrNoQuota = errors.New("the server does not offer QUOTA")

// Quotas returns the limits that apply to the inbox, which on the usual
// server are those of the whole mailbox.
func (r *Reader) Quotas(ctx context.Context) ([]Quota, error) {
	var out []Quota
	err := r.with(ctx, func(c *conn) error {
		if !c.caps.Has(imap.CapQuota) {
			return ErrNoQuota
		}
		var data []imapclient.QuotaData
		err := c.Do("reading the quotas", func() (err error) {
			data, err = c.Client.GetQuotaRoot("INBOX").Wait()
			return err
		})
		if err != nil {
			return err
		}
		for _, d := range data {
			for _, res := range slices.Sorted(maps.Keys(d.Resources)) {
				v := d.Resources[res]
				out = append(out, Quota{Root: d.Root, Resource: strings.ToUpper(string(res)), Usage: v.Usage, Limit: v.Limit})
			}
		}
		return nil
	})
	return out, err
}
