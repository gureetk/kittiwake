package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Identity is someone an account's mail may be sent as (RFC 8621, section
// 6): an address and a name for the From field, with what a client should
// add to new messages from it. Everything but the id is kept sealed.
type Identity struct {
	ID    string
	Name  string
	Email string

	// ReplyTo and Bcc are nil for none.
	ReplyTo, Bcc []EmailAddress

	TextSignature, HTMLSignature string

	// Configured marks an identity the configuration names. It stays as
	// long as the configuration names it, and cannot be destroyed through
	// JMAP.
	Configured bool
}

// EmailAddress is an address with an optional name, as JMAP writes one.
type EmailAddress struct {
	Name  *string `json:"name"`
	Email string  `json:"email"`
}

// MaxIdentities is how many identities one account may have.
const MaxIdentities = 100

// ErrTooManyIdentities is returned by AddIdentity for an account that has
// MaxIdentities already.
var ErrTooManyIdentities = errors.New("the account has as many identities as it may")

// ErrNoIdentity is returned for an identity that is not there.
var ErrNoIdentity = errors.New("no such identity")

// identityData is what is sealed for an identity.
type identityData struct {
	Name          string         `json:"name"`
	Email         string         `json:"email"`
	ReplyTo       []EmailAddress `json:"replyTo"`
	Bcc           []EmailAddress `json:"bcc"`
	TextSignature string         `json:"textSignature"`
	HTMLSignature string         `json:"htmlSignature"`
}

// Identities returns the account's identities in the order they were made.
func (a *Account) Identities(ctx context.Context) ([]Identity, error) {
	var list []Identity
	err := a.st.read(ctx, func(tx *sql.Tx) (err error) {
		list, err = a.identitiesIn(ctx, tx)
		return err
	})
	return list, err
}

func (a *Account) identitiesIn(ctx context.Context, tx *sql.Tx) ([]Identity, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT id, data, configured FROM identities WHERE account = ? ORDER BY created, id", a.key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Identity
	for rows.Next() {
		var (
			id     Identity
			sealed []byte
		)
		if err := rows.Scan(&id.ID, &sealed, &id.Configured); err != nil {
			return nil, err
		}
		plain, err := a.st.seal.open(sealed, a.sealContext("identities.data", id.ID))
		if err != nil {
			return nil, err
		}
		var d identityData
		if err := json.Unmarshal(plain, &d); err != nil {
			return nil, err
		}
		id.Name, id.Email, id.ReplyTo, id.Bcc = d.Name, d.Email, d.ReplyTo, d.Bcc
		id.TextSignature, id.HTMLSignature = d.TextSignature, d.HTMLSignature
		list = append(list, id)
	}
	return list, rows.Err()
}

func (a *Account) sealIdentity(id Identity) ([]byte, error) {
	plain, err := json.Marshal(identityData{
		Name: id.Name, Email: id.Email, ReplyTo: id.ReplyTo, Bcc: id.Bcc,
		TextSignature: id.TextSignature, HTMLSignature: id.HTMLSignature,
	})
	if err != nil {
		return nil, err
	}
	return a.st.seal.seal(plain, a.sealContext("identities.data", id.ID)), nil
}

// AddIdentity keeps a new identity and returns its id.
func (a *Account) AddIdentity(ctx context.Context, id Identity) (string, error) {
	id.ID = newID('i')
	err := a.changeIdentities(ctx, func(t *txn) error {
		var n int
		if err := t.tx.QueryRowContext(ctx, "SELECT count(*) FROM identities WHERE account = ?", a.key).Scan(&n); err != nil {
			return err
		}
		if n >= MaxIdentities {
			return ErrTooManyIdentities
		}
		return a.insertIdentity(t, id)
	})
	if err != nil {
		return "", err
	}
	return id.ID, nil
}

func (a *Account) insertIdentity(t *txn, id Identity) error {
	sealed, err := a.sealIdentity(id)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, "INSERT INTO identities (account, id, data, configured, created) VALUES (?, ?, ?, ?, ?)",
		a.key, id.ID, sealed, id.Configured, time.Now().UnixNano())
	if err != nil {
		return err
	}
	return t.record(TypeIdentity, id.ID, created)
}

// UpdateIdentity replaces what is kept for an identity, except whether it
// is configured, which only SyncIdentities changes.
func (a *Account) UpdateIdentity(ctx context.Context, id Identity) error {
	return a.changeIdentities(ctx, func(t *txn) error {
		sealed, err := a.sealIdentity(id)
		if err != nil {
			return err
		}
		res, err := t.tx.ExecContext(ctx, "UPDATE identities SET data = ? WHERE account = ? AND id = ?", sealed, a.key, id.ID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrNoIdentity
		}
		return t.record(TypeIdentity, id.ID, updated)
	})
}

// RemoveIdentity forgets an identity.
func (a *Account) RemoveIdentity(ctx context.Context, id string) error {
	return a.changeIdentities(ctx, func(t *txn) error {
		return a.deleteIdentity(t, id)
	})
}

func (a *Account) deleteIdentity(t *txn, id string) error {
	res, err := t.tx.ExecContext(t.ctx, "DELETE FROM identities WHERE account = ? AND id = ?", a.key, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNoIdentity
	}
	return t.record(TypeIdentity, id, destroyed)
}

// SyncIdentities makes the configured identities match the configuration:
// one for each address it lists, made with the given name when it is new,
// and none for an address it no longer lists. Identities a client made are
// left alone. Addresses are compared without regard to case.
func (a *Account) SyncIdentities(ctx context.Context, addresses []string, name string) error {
	return a.changeIdentities(ctx, func(t *txn) error {
		list, err := a.identitiesIn(ctx, t.tx)
		if err != nil {
			return err
		}
		have := map[string]bool{}
		for _, id := range list {
			if !id.Configured {
				continue
			}
			key := strings.ToLower(id.Email)
			if have[key] || !slices.ContainsFunc(addresses, func(s string) bool { return strings.EqualFold(s, id.Email) }) {
				if err := a.deleteIdentity(t, id.ID); err != nil {
					return err
				}
				continue
			}
			have[key] = true
		}
		for _, addr := range addresses {
			key := strings.ToLower(addr)
			if have[key] {
				continue
			}
			have[key] = true
			if err := a.insertIdentity(t, Identity{ID: newID('i'), Name: name, Email: addr, Configured: true}); err != nil {
				return err
			}
		}
		return nil
	})
}

// changeIdentities runs fn as one write that may record changes, and tells
// those waiting for changes if any were made.
func (a *Account) changeIdentities(ctx context.Context, fn func(*txn) error) error {
	var moved bool
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		t, err := a.begin(ctx, tx)
		if err != nil {
			return err
		}
		if err := fn(t); err != nil {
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
