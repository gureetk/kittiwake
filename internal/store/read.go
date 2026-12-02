package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"strings"
	"time"
)

// Flags are the IMAP system flags the index keeps, as a bit set. A message
// flagged \Deleted is not indexed at all: JMAP has no such state, and such a
// message is on its way out.
type Flags uint8

const (
	FlagSeen     Flags = 1 << iota // \Seen, JMAP's $seen
	FlagFlagged                    // \Flagged, $flagged
	FlagAnswered                   // \Answered, $answered
	FlagDraft                      // \Draft, $draft
)

// unread reports whether a message with these flags counts as unread:
// neither seen nor a draft.
func (f Flags) unread() bool { return f&(FlagSeen|FlagDraft) == 0 }

// Mailbox is a folder on the mail server as the index knows it.
type Mailbox struct {
	ID string

	// Name is the folder's full IMAP name, with Delimiter between the levels
	// of the hierarchy. Delimiter is empty on a server without one.
	Name      string
	Delimiter string

	// Role is the JMAP role, such as "inbox" or "sent", or empty.
	Role string

	Subscribed bool

	// Selectable is false for a folder that exists only to hold others.
	Selectable bool

	// UIDValidity is the generation of the folder the indexed UIDs belong
	// to, SyncedUID the highest UID looked at so far, and ModSeq the
	// folder's HIGHESTMODSEQ when it was last brought up to date, on a
	// server that has one. All three are zero for a folder not yet synced.
	UIDValidity uint32
	SyncedUID   uint32
	ModSeq      uint64
}

// Place is where a client sees a mailbox: under the mailbox Parent, or at
// the top if it is empty, by the name Name.
type Place struct {
	Name, Parent string
}

// Places works out the place of each mailbox, by id. IMAP names a folder
// by its whole path. JMAP names it by its last part and points to its
// parent. A folder whose parent the server does not list hangs from the
// nearest ancestor it does, and its name keeps the parts in between. So
// a folder that comes, goes or is renamed can move the folders below it.
func Places(boxes []Mailbox) map[string]Place {
	byName := make(map[string]string, len(boxes))
	for _, b := range boxes {
		byName[b.Name] = b.ID
	}
	out := make(map[string]Place, len(boxes))
	for _, b := range boxes {
		p := Place{Name: b.Name}
		if b.Delimiter != "" {
			parts := strings.Split(b.Name, b.Delimiter)
			for i := len(parts) - 1; i > 0; i-- {
				if id, ok := byName[strings.Join(parts[:i], b.Delimiter)]; ok {
					p = Place{Name: strings.Join(parts[i:], b.Delimiter), Parent: id}
					break
				}
			}
		}
		out[b.ID] = p
	}
	return out
}

// Counts are the numbers JMAP gives for a mailbox.
type Counts struct {
	// Emails and Unread count messages, Threads and UnreadThreads count the
	// threads that have a message in the mailbox. A message is unread when
	// it is neither seen nor a draft, and a thread is unread when any of its
	// messages is, wherever that message is.
	Emails, Unread, Threads, UnreadThreads int
}

// Mailboxes returns every mailbox.
func (a *Account) Mailboxes(ctx context.Context) ([]Mailbox, error) {
	var list []Mailbox
	err := a.st.read(ctx, func(tx *sql.Tx) (err error) {
		list, err = a.mailboxesIn(ctx, tx)
		return err
	})
	return list, err
}

// MailboxCounts returns every mailbox, the counts for each that has any
// messages, and the state for mailboxes, all as of one moment. Counting
// looks at every message, so this is for what JMAP shows of a mailbox;
// everything else asks Mailboxes.
func (a *Account) MailboxCounts(ctx context.Context) ([]Mailbox, map[string]Counts, string, error) {
	var (
		list   []Mailbox
		counts map[string]Counts
		state  string
	)
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		var err error
		if list, err = a.mailboxesIn(ctx, tx); err != nil {
			return err
		}
		if counts, err = a.countsIn(ctx, tx); err != nil {
			return err
		}
		state, err = a.stateIn(ctx, tx, TypeMailbox)
		return err
	})
	if err != nil {
		return nil, nil, "", err
	}
	return list, counts, state, nil
}

func (a *Account) mailboxesIn(ctx context.Context, tx *sql.Tx) ([]Mailbox, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, name, delimiter, role, subscribed, selectable, uidvalidity, synced_uid, modseq
		 FROM mailboxes WHERE account = ? ORDER BY id`, a.key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Mailbox
	for rows.Next() {
		var (
			m      Mailbox
			sealed []byte
		)
		if err := rows.Scan(&m.ID, &sealed, &m.Delimiter, &m.Role, &m.Subscribed, &m.Selectable, &m.UIDValidity, &m.SyncedUID, &m.ModSeq); err != nil {
			return nil, err
		}
		name, err := a.st.seal.open(sealed, a.sealContext("mailboxes.name", m.ID))
		if err != nil {
			return nil, err
		}
		m.Name = string(name)
		list = append(list, m)
	}
	return list, rows.Err()
}

// countsQuery counts what is in each mailbox of account ?1, where a
// message with none of the flags ?2 is unread. It makes one row for each
// thread in each mailbox, in the order of an index that holds all it asks
// for, and from those one for each mailbox. A thread is unread when any
// message of it is, in whichever mailbox.
const countsQuery = `
SELECT mailbox, sum(emails), sum(unread), count(*),
       sum(thread IN (SELECT thread FROM emails WHERE account = ?1 AND flags & ?2 = 0))
FROM (SELECT mailbox, thread, count(*) AS emails, sum(flags & ?2 = 0) AS unread
      FROM emails WHERE account = ?1 GROUP BY mailbox, thread)
GROUP BY mailbox`

// countsAt is where the change log stands for what the counts depend on:
// the latest change to a message or to a mailbox. Every write that adds,
// removes, moves or flags a message records a change to it at a new
// position, and the latest change of a type is never forgotten, so the
// counts are the same wherever this is the same. Writes to identities,
// submissions and the like move the log on and leave this where it is.
const countsAt = `SELECT max((SELECT coalesce(max(changed), 0) FROM changes WHERE account = ?1 AND type = ?2),
            (SELECT coalesce(max(changed), 0) FROM changes WHERE account = ?1 AND type = ?3))`

// counted is the counts of an account's mailboxes as they are at one
// position in its change log (see countsAt). While they are being worked
// out, counts is nil and ready is open.
type counted struct {
	at     int64
	counts map[string]Counts
	ready  chan struct{}
}

// countsIn returns the counts as tx sees them. They are worked out once
// for each position countsAt reaches, since several clients ask after
// every change and every one of them is given the same answer.
func (a *Account) countsIn(ctx context.Context, tx *sql.Tx) (map[string]Counts, error) {
	var at int64
	if err := tx.QueryRowContext(ctx, countsAt, a.key, TypeEmail, TypeMailbox).Scan(&at); err != nil {
		return nil, err
	}
	counts, err := a.st.shareCounts(ctx, a.key, at, func() (map[string]Counts, error) {
		return a.countAll(ctx, tx)
	})
	if err != nil {
		return nil, err
	}
	return maps.Clone(counts), nil
}

// shareCounts returns the counts of an account at position at: those kept,
// if they are for that position, or else those another caller is working
// out for it, once it has, or else what work returns. Callers that come
// together after a change then count once between them. A caller whose
// transaction began before the latest change works its own out and keeps
// nothing. What it returns is shared; the caller must not change it.
func (s *Store) shareCounts(ctx context.Context, account, at int64, work func() (map[string]Counts, error)) (map[string]Counts, error) {
	s.mu.Lock()
	kept := s.counts[account]
	if kept != nil && kept.at == at {
		if kept.counts == nil {
			s.mu.Unlock()
			select {
			case <-kept.ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			s.mu.Lock()
		}
		if kept.counts != nil {
			s.mu.Unlock()
			return kept.counts, nil
		}
		// They could not be worked out, so this caller tries.
		kept = s.counts[account]
	}
	if kept != nil && kept.at > at {
		s.mu.Unlock()
		return work()
	}
	mine := &counted{at: at, ready: make(chan struct{})}
	s.counts[account] = mine
	s.mu.Unlock()

	counts, err := work()
	s.mu.Lock()
	if s.counts[account] == mine {
		if err != nil {
			delete(s.counts, account)
		} else {
			mine.counts = counts
		}
	}
	s.mu.Unlock()
	close(mine.ready)
	return counts, err
}

// countAll works out the counts as tx sees them.
func (a *Account) countAll(ctx context.Context, tx *sql.Tx) (map[string]Counts, error) {
	rows, err := tx.QueryContext(ctx, countsQuery, a.key, int(FlagSeen|FlagDraft))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]Counts)
	for rows.Next() {
		var (
			id string
			c  Counts
		)
		if err := rows.Scan(&id, &c.Emails, &c.Unread, &c.Threads, &c.UnreadThreads); err != nil {
			return nil, err
		}
		counts[id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return counts, nil
}

// Email is a message as the index knows it.
type Email struct {
	ID        string
	MailboxID string
	ThreadID  string
	UID       uint32

	// Received is when the server received the message, Sent what its Date
	// header says, or zero if it has none.
	Received time.Time
	Sent     time.Time

	Size     int64
	Flags    Flags
	Keywords []string // other than the system flags, in lower case and sorted

	// Header holds the header fields the index keeps, as they appear in the
	// message. Summary is whatever was last saved with SetSummary, or nil.
	Header  []byte
	Summary []byte
}

// Emails returns the messages with the given ids that exist, in no
// particular order, and the state for messages, as of one moment.
func (a *Account) Emails(ctx context.Context, ids []string) ([]Email, string, error) {
	var (
		list  []Email
		state string
	)
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		var err error
		if list, err = a.emailsIn(ctx, tx, ids); err != nil {
			return err
		}
		state, err = a.stateIn(ctx, tx, TypeEmail)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return list, state, nil
}

func (a *Account) emailsIn(ctx context.Context, tx *sql.Tx, ids []string) ([]Email, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT e.id, e.mailbox, e.thread, e.uid, e.received, e.sent, e.size, e.flags, e.keywords, c.header, c.summary
		 FROM emails e JOIN email_content c ON c.account = e.account AND c.id = e.id
		 WHERE e.account = ? AND e.id IN (SELECT value FROM json_each(?))`, a.key, jsonList(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Email
	for rows.Next() {
		var (
			e        Email
			received int64
			sent     sql.NullInt64
			keywords string
			header   []byte
			summary  []byte
		)
		if err := rows.Scan(&e.ID, &e.MailboxID, &e.ThreadID, &e.UID, &received, &sent, &e.Size, &e.Flags, &keywords, &header, &summary); err != nil {
			return nil, err
		}
		e.Received = time.Unix(received, 0).UTC()
		if sent.Valid {
			e.Sent = time.Unix(sent.Int64, 0).UTC()
		}
		e.Keywords = splitKeywords(keywords)
		if e.Header, err = a.st.seal.open(header, a.sealContext(sealedHeader, e.ID)); err != nil {
			return nil, err
		}
		if summary != nil {
			if e.Summary, err = a.st.seal.open(summary, a.sealContext(sealedSummary, e.ID)); err != nil {
				return nil, err
			}
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

// threadsQuery reads the messages of the threads in the JSON list ?2,
// oldest first. Left to itself, SQLite reads the whole account in the
// order of its ids and keeps the rows of those threads.
const threadsQuery = `SELECT thread, id FROM emails INDEXED BY emails_by_thread
WHERE account = ?1 AND thread IN (SELECT value FROM json_each(?2))
ORDER BY received, id`

// Threads returns the messages in each of the given threads that exist,
// oldest first, and the state for threads, as of one moment.
func (a *Account) Threads(ctx context.Context, ids []string) (map[string][]string, string, error) {
	threads := make(map[string][]string)
	var state string
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		if len(ids) > 0 {
			rows, err := tx.QueryContext(ctx, threadsQuery, a.key, jsonList(ids))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var thread, id string
				if err := rows.Scan(&thread, &id); err != nil {
					return err
				}
				threads[thread] = append(threads[thread], id)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		var err error
		state, err = a.stateIn(ctx, tx, TypeThread)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return threads, state, nil
}

// threadsOfQuery reads the thread of each message in the JSON list ?2.
// Asked for distinct threads, SQLite reads the account's whole index of
// threads instead of looking up each message, so ThreadsOf drops repeats
// itself.
const threadsOfQuery = "SELECT thread FROM emails WHERE account = ?1 AND id IN (SELECT value FROM json_each(?2))"

// ThreadsOf returns the threads of those of the given messages that exist,
// each once.
func (a *Account) ThreadsOf(ctx context.Context, ids []string) ([]string, error) {
	var threads []string
	seen := make(map[string]bool)
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, threadsOfQuery, a.key, jsonList(ids))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var thread string
			if err := rows.Scan(&thread); err != nil {
				return err
			}
			if !seen[thread] {
				seen[thread] = true
				threads = append(threads, thread)
			}
		}
		return rows.Err()
	})
	return threads, err
}

// SetSummary keeps what was worked out from a message's body, such as its
// preview, so that it need not be fetched again. A message's content never
// changes, so this is not a change to the message. A message that no longer
// exists is ignored.
func (a *Account) SetSummary(ctx context.Context, id string, summary []byte) error {
	sealed := a.st.seal.seal(summary, a.sealContext(sealedSummary, id))
	_, err := a.st.db.ExecContext(ctx, "UPDATE email_content SET summary = ? WHERE account = ? AND id = ?", sealed, a.key, id)
	return err
}

// The names a message's header and summary are sealed under. They say
// "emails" because that is the table the two were first kept in, and a
// value sealed under one name does not open under another.
const (
	sealedHeader  = "emails.header"
	sealedSummary = "emails.summary"
)

// Indexed is what a folder sync needs to know about a message in the
// index.
type Indexed struct {
	ID       string
	Flags    Flags
	Keywords []string
}

// Folder returns the index's view of one folder, by its IMAP name: the
// mailbox, and the messages in it by UID. It returns nil for a folder the
// index does not know.
func (a *Account) Folder(ctx context.Context, name string) (*Mailbox, map[uint32]Indexed, error) {
	var (
		box  *Mailbox
		uids map[uint32]Indexed
	)
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		list, err := a.mailboxesIn(ctx, tx)
		if err != nil {
			return err
		}
		for i := range list {
			if list[i].Name == name {
				box = &list[i]
			}
		}
		if box == nil {
			return nil
		}
		rows, err := tx.QueryContext(ctx,
			"SELECT uid, id, flags, keywords FROM emails WHERE account = ? AND mailbox = ?", a.key, box.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		uids = make(map[uint32]Indexed)
		for rows.Next() {
			var (
				uid      uint32
				e        Indexed
				keywords string
			)
			if err := rows.Scan(&uid, &e.ID, &e.Flags, &keywords); err != nil {
				return err
			}
			e.Keywords = splitKeywords(keywords)
			uids[uid] = e
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	return box, uids, nil
}

// jsonList encodes ids for SQLite's json_each, which is how a list is
// passed as one parameter.
func jsonList(ids []string) string {
	b, _ := json.Marshal(ids) // a []string always marshals
	return string(b)
}

func splitKeywords(s string) []string {
	if s == "" {
		return []string{}
	}
	return strings.Split(s, " ")
}
