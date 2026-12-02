package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// UploadLife is how long an upload is kept. RFC 8620 asks for at least an
// hour; a client that uploads an attachment and then writes the rest of
// the message may take longer.
const UploadLife = 24 * time.Hour

// MaxUploads is how many bytes of uploads one account may have kept at a
// time. Each upload counts as uploadCost bytes more than its size.
const MaxUploads = 256 << 20

// uploadCost is what an upload takes beyond its data: its row, its id and
// type, and the seal. It is counted so that uploads of nothing cannot pile
// up without end.
const uploadCost = 4 << 10

// ErrNoUpload is returned for an upload that is not there, or has expired.
var ErrNoUpload = errors.New("no such upload")

// ErrUploadsFull is returned by AddUpload when the account's uploads would
// take more than MaxUploads.
var ErrUploadsFull = errors.New("too much has been uploaded; try again later")

// Upload is a blob a client uploaded.
type Upload struct {
	ID   string
	Type string
	Data []byte
}

// AddUpload keeps a blob, sealed, and returns its id. Uploads older than
// UploadLife are removed first.
func (a *Account) AddUpload(ctx context.Context, typ string, data []byte) (string, error) {
	id := newID('u')
	now := time.Now()
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM uploads WHERE account = ? AND created < ?", a.key, now.Add(-UploadLife).Unix()); err != nil {
			return err
		}
		var total int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(size), 0) + count(*) * ? FROM uploads WHERE account = ?", uploadCost, a.key).Scan(&total); err != nil {
			return err
		}
		if total+int64(len(data))+uploadCost > a.st.uploadLimit {
			return ErrUploadsFull
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO uploads (account, id, type, size, data, created) VALUES (?, ?, ?, ?, ?, ?)",
			a.key, id, typ, len(data), a.st.seal.seal(data, a.sealContext("uploads.data", id)), now.Unix())
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// Upload returns an upload that has not expired.
func (a *Account) Upload(ctx context.Context, id string) (*Upload, error) {
	var (
		u       = Upload{ID: id}
		sealed  []byte
		created int64
	)
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT type, data, created FROM uploads WHERE account = ? AND id = ?", a.key, id).
			Scan(&u.Type, &sealed, &created)
	})
	if errors.Is(err, sql.ErrNoRows) || err == nil && time.Since(time.Unix(created, 0)) > UploadLife {
		return nil, ErrNoUpload
	}
	if err != nil {
		return nil, err
	}
	if u.Data, err = a.st.seal.open(sealed, a.sealContext("uploads.data", id)); err != nil {
		return nil, err
	}
	return &u, nil
}

// FindMessage returns the id of the message in a mailbox with the given
// Message-ID and size, if the index has one. It finds a message just
// added where the server did not say its UID.
func (a *Account) FindMessage(ctx context.Context, mailbox, messageID string, size int64) (string, bool, error) {
	hash := a.hashMessageID(messageID)
	if hash == nil {
		return "", false, nil
	}
	var id string
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			"SELECT id FROM emails WHERE account = ? AND mailbox = ? AND message_hash = ? AND size = ? AND uid > 0 ORDER BY uid DESC LIMIT 1",
			a.key, mailbox, hash, size).Scan(&id)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}
