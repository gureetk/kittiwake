package imapread

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/gureetk/kittiwake/internal/imapconn"
)

// Writer changes the mailbox, over the reader's connections. It is the
// one part of the package that does: everything on Reader leaves the
// mailbox as it is. Each method opens the folder it works on with SELECT,
// and a test holds each to the commands it needs.
//
// No change is ever sent twice. Where the reader tries again on a new
// connection, the writer reports the failure: the server may have carried
// the command out before the connection broke. See Reader.once.
//
// It never sends a bare EXPUNGE, which would remove every message marked
// \Deleted in the folder, other clients' too. Where the server cannot
// expunge by UID, messages are marked \Deleted and left: the index leaves
// such messages out, so they are gone for JMAP clients, and the server
// removes them when another client expunges.
type Writer struct {
	r *Reader
}

// NewWriter returns a Writer that uses r's connections.
func NewWriter(r *Reader) *Writer { return &Writer{r: r} }

// Refusal is the server declining a change: it understood the command and
// answered NO or BAD. Nothing is wrong with the connection, and asking
// again will get the same answer. A server that cannot be reached, or that
// says it is unavailable for now, is not a Refusal.
type Refusal struct {
	// Code is the response code the server gave with its answer, such as
	// OVERQUOTA, or empty.
	Code imap.ResponseCode

	// Text is the server's own explanation. It is for whoever asked for
	// the change, and not for logs: it can name a folder.
	Text string

	err error
}

func (r *Refusal) Error() string { return r.err.Error() }
func (r *Refusal) Unwrap() error { return r.err }

// change runs fn, which changes the mailbox, once (see Reader.once), and
// sorts out the server's answer: a folder that is missing stays
// ErrNoFolder, and any other NO or BAD becomes a *Refusal.
func (w *Writer) change(ctx context.Context, fn func(*conn) error) error {
	return w.r.once(ctx, func(c *conn) error {
		// A change can alter the folder the connection has open, or close
		// it, so what is remembered about it is no longer sure.
		c.forget()
		err := fn(c)
		var answer *imapconn.ServerError
		switch {
		case err == nil, errors.Is(err, ErrNoFolder), !errors.As(err, &answer):
			return err
		case answer.Kind == imap.StatusResponseTypeBye, answer.Code == imap.ResponseCodeUnavailable:
			return err
		}
		return &Refusal{Code: answer.Code, Text: answer.Text, err: err}
	})
}

// selectFolder opens a folder for changes. If validity is not zero and the
// folder's UIDVALIDITY differs from it, it returns ErrRenumbered.
//
// The connection remembers nothing about the folder: only a folder opened
// read-only is read from without opening it again.
func (c *conn) selectFolder(name string, validity uint32) (*imap.SelectData, error) {
	c.forget()
	var data *imap.SelectData
	err := c.Do("opening a folder for changes", func() (err error) {
		data, err = c.Client.Select(name, nil).Wait()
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
	return data, nil
}

func uidSet(uids []uint32) imap.UIDSet {
	var set imap.UIDSet
	for _, uid := range uids {
		set.AddNum(imap.UID(uid))
	}
	return set
}

func imapFlags(flags []string) []imap.Flag {
	out := make([]imap.Flag, len(flags))
	for i, f := range flags {
		out[i] = imap.Flag(f)
	}
	return out
}

// SetFlags adds and removes flags on messages in a folder. Flags neither
// added nor removed stay as they are, so a change another client made in
// the meantime is kept.
func (w *Writer) SetFlags(ctx context.Context, folder string, validity uint32, uids []uint32, add, remove []string) error {
	if len(uids) == 0 || len(add)+len(remove) == 0 {
		return nil
	}
	return w.change(ctx, func(c *conn) error {
		if _, err := c.selectFolder(folder, validity); err != nil {
			return err
		}
		set := uidSet(uids)
		for _, change := range []struct {
			op    imap.StoreFlagsOp
			flags []string
		}{{imap.StoreFlagsAdd, add}, {imap.StoreFlagsDel, remove}} {
			if len(change.flags) == 0 {
				continue
			}
			err := c.Do("changing flags", func() error {
				return c.Client.Store(set, &imap.StoreFlags{Op: change.op, Silent: true, Flags: imapFlags(change.flags)}, nil).Close()
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Moved is where messages went: for each UID in the folder they left, the
// UID in the folder they reached, under that folder's UIDVALIDITY. UIDs is
// nil when the server does not say (it has neither MOVE nor UIDPLUS), and
// the folders have to be synced to find out.
type Moved struct {
	UIDValidity uint32
	UIDs        map[uint32]uint32
}

// Move moves messages to another folder: with MOVE where the server has
// it, otherwise by copying them, marking the originals \Deleted and, where
// the server can, expunging those by UID.
func (w *Writer) Move(ctx context.Context, from string, validity uint32, uids []uint32, to string) (Moved, error) {
	if len(uids) == 0 {
		return Moved{UIDs: map[uint32]uint32{}}, nil
	}
	var moved Moved
	err := w.change(ctx, func(c *conn) error {
		if _, err := c.selectFolder(from, validity); err != nil {
			return err
		}
		set := uidSet(uids)
		if c.caps.Has(imap.CapMove) || c.caps.Has(imap.CapIMAP4rev2) {
			var data *imapclient.MoveData
			err := c.Do("moving messages", func() (err error) {
				data, err = c.Client.Move(set, to).Wait()
				return err
			})
			if err != nil {
				return moveError(err)
			}
			moved = Moved{UIDValidity: data.UIDValidity, UIDs: pairs(data.SourceUIDs, data.DestUIDs, len(uids))}
			return nil
		}
		var data *imap.CopyData
		err := c.Do("copying messages", func() (err error) {
			data, err = c.Client.Copy(set, to).Wait()
			return err
		})
		if err != nil {
			return moveError(err)
		}
		moved = Moved{UIDValidity: data.UIDValidity, UIDs: pairs(data.SourceUIDs, data.DestUIDs, len(uids))}
		return c.remove(set)
	})
	return moved, err
}

// moveError turns a refusal into ErrNoFolder where the folder a message
// was to go to is missing. Servers say so with TRYCREATE.
func moveError(err error) error {
	var refused *imapconn.ServerError
	if errors.As(err, &refused) && refused.Code == imap.ResponseCodeTryCreate || missing(err) {
		return fmt.Errorf("%w: %w", ErrNoFolder, err)
	}
	return err
}

// pairs matches the UIDs a COPYUID response gives, in order. The response
// answers for at most asked messages. A server that names more is not
// believed, and its sets are not written out: a range takes a few bytes to
// name four thousand million UIDs.
func pairs(from, to imap.NumSet, asked int) map[uint32]uint32 {
	src, ok1 := from.(imap.UIDSet)
	dst, ok2 := to.(imap.UIDSet)
	if !ok1 || !ok2 || !within(src, asked) || !within(dst, asked) {
		return nil
	}
	a, aok := src.Nums()
	b, bok := dst.Nums()
	if !aok || !bok || len(a) != len(b) || len(a) == 0 {
		return nil
	}
	out := make(map[uint32]uint32, len(a))
	for i := range a {
		out[uint32(a[i])] = uint32(b[i])
	}
	return out
}

// within reports whether a set names at most most UIDs. A set with "*"
// in it may pass, but cannot be written out (Nums refuses it).
func within(set imap.UIDSet, most int) bool {
	total := uint64(0)
	for _, r := range set {
		total += uint64(r.Stop-r.Start) + 1
	}
	return total <= uint64(most)
}

// remove marks messages \Deleted in the selected folder and expunges them
// by UID where the server can.
func (c *conn) remove(set imap.UIDSet) error {
	err := c.Do("marking messages deleted", func() error {
		return c.Client.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close()
	})
	if err != nil {
		return err
	}
	if !c.caps.Has(imap.CapUIDPlus) && !c.caps.Has(imap.CapIMAP4rev2) {
		return nil
	}
	return c.Do("expunging messages", func() error {
		return c.Client.UIDExpunge(set).Close()
	})
}

// Delete removes messages from a folder for good.
func (w *Writer) Delete(ctx context.Context, folder string, validity uint32, uids []uint32) error {
	if len(uids) == 0 {
		return nil
	}
	return w.change(ctx, func(c *conn) error {
		if _, err := c.selectFolder(folder, validity); err != nil {
			return err
		}
		return c.remove(uidSet(uids))
	})
}

// Appended is where Append put a message. UID is zero when the server
// does not say (it lacks UIDPLUS), and the folder has to be synced to find
// out.
type Appended struct {
	UIDValidity uint32
	UID         uint32
}

// appendChunk is how much of a message is written under one time limit,
// so that a large message on a slow line is not cut off while it is still
// moving.
const appendChunk = 32 << 10

// Append adds a message to a folder, with the flags and the received date
// given. A zero date leaves it to the server.
//
// A message is announced by its size and then sent. If sending stops
// short, the server takes whatever comes next on the connection for the
// rest of the message. A failure part-way is therefore not the server's
// answer, and ends the connection, as imapconn.Conn.Do says.
func (w *Writer) Append(ctx context.Context, folder string, flags []string, date time.Time, message []byte) (Appended, error) {
	var out Appended
	err := w.change(ctx, func(c *conn) error {
		limit := w.r.commandTimeout
		err := c.DoMoving("adding a message", func(more func(time.Duration)) error {
			cmd := c.Client.Append(folder, int64(len(message)), &imap.AppendOptions{Flags: imapFlags(flags), Time: date})
			for rest := message; len(rest) > 0; {
				n := min(len(rest), appendChunk)
				if _, err := cmd.Write(rest[:n]); err != nil {
					cmd.Close()
					return err
				}
				rest = rest[n:]
				more(limit)
			}
			if err := cmd.Close(); err != nil {
				return err
			}
			// What was written last may still be on its way, and the server
			// files the message before it answers.
			more(appendReplyLimits * limit)
			data, err := cmd.Wait()
			if err != nil {
				return err
			}
			out = Appended{UIDValidity: data.UIDValidity, UID: uint32(data.UID)}
			return nil
		})
		return moveError(err)
	})
	return out, err
}

// appendReplyLimits is how many command time limits the server gets to
// answer once a whole message has been handed over.
const appendReplyLimits = 4

// CreateFolder makes a folder.
func (w *Writer) CreateFolder(ctx context.Context, name string) error {
	return w.folderCommand(ctx, "making a folder", false, func(c *imapclient.Client) error {
		return c.Create(name, nil).Wait()
	})
}

// RenameFolder renames a folder, which also moves it in the hierarchy.
func (w *Writer) RenameFolder(ctx context.Context, from, to string) error {
	return w.folderCommand(ctx, "renaming a folder", true, func(c *imapclient.Client) error {
		return c.Rename(from, to, nil).Wait()
	})
}

// DeleteFolder deletes a folder and whatever is in it.
func (w *Writer) DeleteFolder(ctx context.Context, name string) error {
	return w.folderCommand(ctx, "deleting a folder", true, func(c *imapclient.Client) error {
		return c.Delete(name).Wait()
	})
}

// Subscribe subscribes to a folder, or with on false unsubscribes.
func (w *Writer) Subscribe(ctx context.Context, name string, on bool) error {
	return w.folderCommand(ctx, "subscribing to a folder", true, func(c *imapclient.Client) error {
		if on {
			return c.Subscribe(name).Wait()
		}
		return c.Unsubscribe(name).Wait()
	})
}

// folderCommand runs a command on a folder. With existing, a refusal
// that says the folder is missing becomes ErrNoFolder.
func (w *Writer) folderCommand(ctx context.Context, action string, existing bool, fn func(*imapclient.Client) error) error {
	return w.change(ctx, func(c *conn) error {
		err := c.Do(action, func() error { return fn(c.Client) })
		if existing {
			return moveError(err)
		}
		return err
	})
}
