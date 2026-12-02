package store

import (
	"context"
	"database/sql"
	"strings"
)

// RenameMailbox records that Kittiwake renamed the folder from to to on
// the server. Folders under it, whose names start with from and the
// delimiter, are renamed with it, as IMAP renames them. Each keeps its id,
// which a client following the folder by id needs; a rename the index only
// sees in a sync looks like one folder going and another coming.
func (a *Account) RenameMailbox(ctx context.Context, from, to, delimiter string) error {
	var moved bool
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		t, err := a.begin(ctx, tx)
		if err != nil {
			return err
		}
		boxes, err := a.mailboxesIn(ctx, tx)
		if err != nil {
			return err
		}
		for _, b := range boxes {
			name := ""
			switch {
			case b.Name == from:
				name = to
			case delimiter != "" && strings.HasPrefix(b.Name, from+delimiter):
				name = to + strings.TrimPrefix(b.Name, from)
			default:
				continue
			}
			_, err := tx.ExecContext(ctx, "UPDATE mailboxes SET name_hash = ?, name = ? WHERE account = ? AND id = ?",
				a.st.seal.hash("folder", name), a.st.seal.seal([]byte(name), a.sealContext("mailboxes.name", b.ID)), a.key, b.ID)
			if err != nil {
				return err
			}
			if err := t.record(TypeMailbox, b.ID, updated); err != nil {
				return err
			}
		}
		// A folder renamed into place above others becomes their parent.
		if err := t.touchMoved(Places(boxes)); err != nil {
			return err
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

// SetSubscribed records that Kittiwake subscribed to a folder, or with on
// false unsubscribed from it.
func (a *Account) SetSubscribed(ctx context.Context, id string, on bool) error {
	var moved bool
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		t, err := a.begin(ctx, tx)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE mailboxes SET subscribed = ? WHERE account = ? AND id = ? AND subscribed != ?", on, a.key, id, on)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			if err := t.record(TypeMailbox, id, updated); err != nil {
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
