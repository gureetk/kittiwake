package store

import (
	"context"
	"database/sql"
)

// Changed returns a channel that is closed the next time something changes
// in the account's part of the index: a message, a thread or a mailbox.
// Ask again after it closes, for the change after that.
//
// It says only that something changed. The states say what.
func (a *Account) Changed() <-chan struct{} {
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	ch, ok := a.st.waiting[a.key]
	if !ok {
		ch = make(chan struct{})
		a.st.waiting[a.key] = ch
	}
	return ch
}

// changed wakes whoever waits for a change to the account.
func (s *Store) changed(account int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.waiting[account]; ok {
		close(ch)
		delete(s.waiting, account)
	}
}

// States are the states of everything a client can be told has changed,
// read at one moment.
type States struct {
	Mailbox, Email, Thread string

	// EmailDelivery changes when a message arrives and on no other change
	// (RFC 8621, section 1.5). Here it is the latest position at which a
	// message joined the index. A message that moves keeps its place, so
	// a move does not count; one that another client saves to a folder,
	// such as a sent message, does.
	EmailDelivery string

	Identity, EmailSubmission string
}

// States returns the account's states.
func (a *Account) States(ctx context.Context) (States, error) {
	var out States
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		for _, t := range []struct {
			typ  Type
			into *string
		}{{TypeMailbox, &out.Mailbox}, {TypeEmail, &out.Email}, {TypeThread, &out.Thread},
			{TypeIdentity, &out.Identity}, {TypeEmailSubmission, &out.EmailSubmission}} {
			state, err := a.stateIn(ctx, tx, t.typ)
			if err != nil {
				return err
			}
			*t.into = state
		}
		var delivered int64
		err := tx.QueryRowContext(ctx, "SELECT coalesce(max(created), 0) FROM changes WHERE account = ? AND type = ?",
			a.key, TypeEmail).Scan(&delivered)
		if err != nil {
			return err
		}
		out.EmailDelivery = a.st.state(delivered)
		return nil
	})
	return out, err
}
