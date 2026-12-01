package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Submission is a message handed to the mail server for sending (RFC 8621,
// section 7). Its envelope and the server's replies name the recipients,
// so they are kept sealed; the ids and the time are in the clear.
type Submission struct {
	ID       string
	Identity string
	Email    string
	Thread   string
	SendAt   time.Time

	MailFrom string
	RcptTo   []string

	// Delivery is the mail server's word on each recipient.
	Delivery map[string]Delivery
}

// Delivery is what is known of a message's way to one recipient.
type Delivery struct {
	SMTPReply string `json:"smtpReply"`
	Delivered string `json:"delivered"`
	Displayed string `json:"displayed"`
}

// SubmissionLife is how long a submission is kept after it was sent. RFC
// 8621 lets a server forget a submission once it is done with it; a client
// that wants to show what was sent, and how, has a week.
const SubmissionLife = 7 * 24 * time.Hour

// ErrNoSubmission is returned for a submission that is not there.
var ErrNoSubmission = errors.New("no such submission")

type submissionData struct {
	MailFrom string              `json:"mailFrom"`
	RcptTo   []string            `json:"rcptTo"`
	Delivery map[string]Delivery `json:"delivery"`
}

// AddSubmission keeps a record of a message sent and returns its id.
// Submissions older than SubmissionLife are forgotten at the same time.
//
// The id is returned even when the record could not be kept. The message
// has gone by then, and its sender still has to be able to name it.
func (a *Account) AddSubmission(ctx context.Context, sub Submission) (string, error) {
	sub.ID = newID('s')
	if sub.SendAt.IsZero() {
		sub.SendAt = time.Now()
	}
	plain, err := json.Marshal(submissionData{MailFrom: sub.MailFrom, RcptTo: sub.RcptTo, Delivery: sub.Delivery})
	if err != nil {
		return sub.ID, err
	}
	err = a.logged(ctx, func(t *txn) error {
		if err := a.pruneSubmissions(t, time.Now().Add(-SubmissionLife)); err != nil {
			return err
		}
		_, err := t.tx.ExecContext(ctx,
			"INSERT INTO submissions (account, id, identity, email, thread, send_at, data) VALUES (?, ?, ?, ?, ?, ?, ?)",
			a.key, sub.ID, sub.Identity, sub.Email, sub.Thread, sub.SendAt.UnixMilli(),
			a.st.seal.seal(plain, a.sealContext("submissions.data", sub.ID)))
		if err != nil {
			return err
		}
		return t.record(TypeEmailSubmission, sub.ID, created)
	})
	return sub.ID, err
}

// pruneSubmissions forgets submissions sent before cut.
func (a *Account) pruneSubmissions(t *txn, cut time.Time) error {
	rows, err := t.tx.QueryContext(t.ctx, "SELECT id FROM submissions WHERE account = ? AND send_at < ?", a.key, cut.UnixMilli())
	if err != nil {
		return err
	}
	var old []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		old = append(old, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range old {
		if err := a.deleteSubmission(t, id); err != nil {
			return err
		}
	}
	return nil
}

// Submissions returns the account's submissions, oldest first.
func (a *Account) Submissions(ctx context.Context) ([]Submission, error) {
	var list []Submission
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			"SELECT id, identity, email, thread, send_at, data FROM submissions WHERE account = ? ORDER BY send_at, id", a.key)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				sub    Submission
				sendAt int64
				sealed []byte
			)
			if err := rows.Scan(&sub.ID, &sub.Identity, &sub.Email, &sub.Thread, &sendAt, &sealed); err != nil {
				return err
			}
			plain, err := a.st.seal.open(sealed, a.sealContext("submissions.data", sub.ID))
			if err != nil {
				return err
			}
			var d submissionData
			if err := json.Unmarshal(plain, &d); err != nil {
				return err
			}
			sub.SendAt = time.UnixMilli(sendAt)
			sub.MailFrom, sub.RcptTo, sub.Delivery = d.MailFrom, d.RcptTo, d.Delivery
			list = append(list, sub)
		}
		return rows.Err()
	})
	return list, err
}

// RemoveSubmission forgets a submission. The message it sent is not
// affected.
func (a *Account) RemoveSubmission(ctx context.Context, id string) error {
	return a.logged(ctx, func(t *txn) error { return a.deleteSubmission(t, id) })
}

func (a *Account) deleteSubmission(t *txn, id string) error {
	res, err := t.tx.ExecContext(t.ctx, "DELETE FROM submissions WHERE account = ? AND id = ?", a.key, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNoSubmission
	}
	return t.record(TypeEmailSubmission, id, destroyed)
}
