package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Subscription is a push subscription (RFC 8620, section 7.2): where to
// post a device's push messages, and which ones it wants.
//
// Its address, keys and verification code are secrets, kept sealed, and
// so is the client's own name for it.
type Subscription struct {
	ID string

	// Device is the device that made it. Only that device sees it.
	Device string

	ClientID string // the client's deviceClientId
	URL      string
	Keys     *PushKeys // nil if the client gave none

	// Code is the verification code posted to the address. Verified is set
	// once the client has sent it back.
	Code     string
	Verified bool

	Expires time.Time // zero if it does not expire
	Types   []string  // nil for every type
	Created time.Time
}

// PushKeys are a device's keys for encrypting push messages, as the client
// sent them.
type PushKeys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// MaxSubscriptions is how many push subscriptions one device may have.
const MaxSubscriptions = 16

// ErrTooManySubscriptions is returned by AddSubscription for a device that
// has MaxSubscriptions already.
var ErrTooManySubscriptions = errors.New("the device has as many push subscriptions as it may")

// ErrNoSubscription is returned for a subscription that is not there.
var ErrNoSubscription = errors.New("no such push subscription")

// AddSubscription keeps a new push subscription and returns its id. The
// device must exist.
func (a *Account) AddSubscription(ctx context.Context, sub Subscription) (string, error) {
	id := newID('p')
	created := sub.Created
	if created.IsZero() {
		created = time.Now()
	}
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM push_subscriptions WHERE account = ? AND device = ?",
			a.key, sub.Device).Scan(&n); err != nil {
			return err
		}
		if n >= MaxSubscriptions {
			return ErrTooManySubscriptions
		}
		var keys []byte
		if sub.Keys != nil {
			plain, err := json.Marshal(sub.Keys)
			if err != nil {
				return err
			}
			keys = a.st.seal.seal(plain, a.sealContext("push_subscriptions.keys", id))
		}
		types, err := encodeTypes(sub.Types)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO push_subscriptions (account, id, device, client_id, url, keys, code, verified, expires, types, created)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			a.key, id, sub.Device,
			a.st.seal.seal([]byte(sub.ClientID), a.sealContext("push_subscriptions.client_id", id)),
			a.st.seal.seal([]byte(sub.URL), a.sealContext("push_subscriptions.url", id)),
			keys,
			a.st.seal.seal([]byte(sub.Code), a.sealContext("push_subscriptions.code", id)),
			sub.Verified, unixOrNull(sub.Expires), types, created.Unix())
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// Subscriptions returns the push subscriptions a device made, oldest
// first, or every device's if device is empty.
func (a *Account) Subscriptions(ctx context.Context, device string) ([]Subscription, error) {
	query := `SELECT id, device, client_id, url, keys, code, verified, expires, types, created
	          FROM push_subscriptions WHERE account = ?1 AND (?2 = '' OR device = ?2) ORDER BY created, id`
	var list []Subscription
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, query, a.key, device)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			sub, err := a.scanSubscription(rows)
			if err != nil {
				return err
			}
			list = append(list, sub)
		}
		return rows.Err()
	})
	return list, err
}

func (a *Account) scanSubscription(rows *sql.Rows) (Subscription, error) {
	var (
		sub                 Subscription
		clientID, url, code []byte
		keys                []byte
		types               sql.NullString
		expires             sql.NullInt64
		created             int64
		openErr             error
		open                = func(sealed []byte, column string) string {
			plain, err := a.st.seal.open(sealed, a.sealContext("push_subscriptions."+column, sub.ID))
			if err != nil {
				openErr = err
			}
			return string(plain)
		}
	)
	if err := rows.Scan(&sub.ID, &sub.Device, &clientID, &url, &keys, &code, &sub.Verified, &expires, &types, &created); err != nil {
		return sub, err
	}
	sub.ClientID = open(clientID, "client_id")
	sub.URL = open(url, "url")
	sub.Code = open(code, "code")
	if keys != nil {
		sub.Keys = new(PushKeys)
		if err := json.Unmarshal([]byte(open(keys, "keys")), sub.Keys); err != nil && openErr == nil {
			openErr = err
		}
	}
	if openErr != nil {
		return sub, openErr
	}
	if expires.Valid {
		sub.Expires = time.Unix(expires.Int64, 0).UTC()
	}
	if types.Valid {
		if err := json.Unmarshal([]byte(types.String), &sub.Types); err != nil {
			return sub, err
		}
		if sub.Types == nil {
			sub.Types = []string{}
		}
	}
	sub.Created = time.Unix(created, 0).UTC()
	return sub, nil
}

// UpdateSubscription saves what may change in a device's push
// subscription: whether it is verified, when it expires and the types it
// wants. The rest stays as it was made.
func (a *Account) UpdateSubscription(ctx context.Context, sub Subscription) error {
	types, err := encodeTypes(sub.Types)
	if err != nil {
		return err
	}
	return a.st.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"UPDATE push_subscriptions SET verified = ?, expires = ?, types = ? WHERE account = ? AND device = ? AND id = ?",
			sub.Verified, unixOrNull(sub.Expires), types, a.key, sub.Device, sub.ID)
		if err != nil {
			return err
		}
		return oneRow(res)
	})
}

// RemoveSubscription deletes a device's push subscription. An empty device
// matches any.
func (a *Account) RemoveSubscription(ctx context.Context, device, id string) error {
	return a.st.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"DELETE FROM push_subscriptions WHERE account = ?1 AND id = ?2 AND (?3 = '' OR device = ?3)",
			a.key, id, device)
		if err != nil {
			return err
		}
		return oneRow(res)
	})
}

// PruneSubscriptions deletes the push subscriptions that have expired by
// now, and those not verified by unverifiedBefore. It returns how many
// went.
func (a *Account) PruneSubscriptions(ctx context.Context, now, unverifiedBefore time.Time) (int, error) {
	var n int64
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"DELETE FROM push_subscriptions WHERE account = ? AND ((expires IS NOT NULL AND expires <= ?) OR (verified = 0 AND created < ?))",
			a.key, now.Unix(), unverifiedBefore.Unix())
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return int(n), err
}

func oneRow(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNoSubscription
	}
	return nil
}

func unixOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}

func encodeTypes(types []string) (any, error) {
	if types == nil {
		return nil, nil
	}
	b, err := json.Marshal(types)
	return string(b), err
}
