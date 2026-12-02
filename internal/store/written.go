package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// Written is what Kittiwake itself has just changed on the mail server.
// Record puts it into the index at once, so that clients see the change,
// and are told of it, without waiting for the next sync. The next sync
// finds the folders as the index has them and changes nothing more.
type Written struct {
	Flags   []WrittenFlags
	Moves   []WrittenMove
	Removed []string // ids of messages deleted for good
}

// WrittenFlags gives a message's flags after a change.
type WrittenFlags struct {
	ID       string
	Flags    Flags
	Keywords []string
}

// WrittenMove says where a message went: its new folder, and its UID
// there under the folder's UIDVALIDITY.
type WrittenMove struct {
	ID          string
	Mailbox     string
	UIDValidity uint32
	UID         uint32
}

// Record writes w into the index. A message the index no longer has is
// passed over, and so is a move into a folder the index has under another
// UIDVALIDITY: the next sync of the folders sorts those out.
func (a *Account) Record(ctx context.Context, w *Written) error {
	var moved bool
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		// A sync that read the mailbox before this change must not write
		// what it found over it. Writes are taken in turn, so one that
		// comes after this sees the mark moved.
		a.wrote()
		t, err := a.begin(ctx, tx)
		if err != nil {
			return err
		}
		ap := &applier{txn: t, pool: make(map[poolKey][]pooled)}
		for _, f := range w.Flags {
			if err := ap.writtenFlags(f); err != nil {
				return err
			}
		}
		for _, m := range w.Moves {
			if err := ap.writtenMove(m); err != nil {
				return err
			}
		}
		if len(w.Removed) > 0 {
			ids, err := json.Marshal(w.Removed)
			if err != nil {
				return err
			}
			if err := ap.poolWhere("id IN (SELECT value FROM json_each(?))", string(ids)); err != nil {
				return err
			}
			if err := ap.destroyPooled(); err != nil {
				return err
			}
		}
		if err := t.finish(); err != nil {
			return err
		}
		moved = t.seq != t.began
		return nil
	})
	if err == nil && moved {
		a.st.changed(a.key)
	}
	return err
}

func (ap *applier) writtenFlags(f WrittenFlags) error {
	var (
		box, thread string
		flags       Flags
		keywords    string
	)
	err := ap.tx.QueryRowContext(ap.ctx,
		"SELECT mailbox, thread, flags, keywords FROM emails WHERE account = ? AND id = ? AND uid > 0",
		ap.a.key, f.ID).Scan(&box, &thread, &flags, &keywords)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := joinKeywords(f.Keywords)
	if flags == f.Flags && keywords == now {
		return nil
	}
	if _, err := ap.tx.ExecContext(ap.ctx, "UPDATE emails SET flags = ?, keywords = ? WHERE account = ? AND id = ?",
		f.Flags, now, ap.a.key, f.ID); err != nil {
		return err
	}
	ap.touch(box)
	if flags.unread() != f.Flags.unread() {
		ap.touchThread(thread)
	}
	return ap.record(TypeEmail, f.ID, updated)
}

func (ap *applier) writtenMove(m WrittenMove) error {
	var from string
	err := ap.tx.QueryRowContext(ap.ctx, "SELECT mailbox FROM emails WHERE account = ? AND id = ? AND uid > 0",
		ap.a.key, m.ID).Scan(&from)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var validity uint32
	err = ap.tx.QueryRowContext(ap.ctx, "SELECT uidvalidity FROM mailboxes WHERE account = ? AND id = ?",
		ap.a.key, m.Mailbox).Scan(&validity)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (validity == 0 || validity != m.UIDValidity) {
		return nil
	}
	if err != nil {
		return err
	}

	// A sync that ran between the move and now may have found the message
	// in its new folder and taken it for a new one. It is this one.
	var other string
	err = ap.tx.QueryRowContext(ap.ctx, "SELECT id FROM emails WHERE account = ? AND mailbox = ? AND uid = ?",
		ap.a.key, m.Mailbox, m.UID).Scan(&other)
	switch {
	case err == nil && other != m.ID:
		if err := ap.poolWhere("id = ?", other); err != nil {
			return err
		}
		if err := ap.destroyPooled(); err != nil {
			return err
		}
		clear(ap.pool)
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}

	if _, err := ap.tx.ExecContext(ap.ctx, "UPDATE emails SET mailbox = ?, uid = ? WHERE account = ? AND id = ?",
		m.Mailbox, m.UID, ap.a.key, m.ID); err != nil {
		return err
	}
	// The thread keeps its messages and their flags, so the counts of no
	// other mailbox change.
	ap.touch(from)
	ap.touch(m.Mailbox)
	return ap.record(TypeEmail, m.ID, updated)
}
