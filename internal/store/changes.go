package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Type names a kind of JMAP object the index tracks changes for.
type Type int

const (
	TypeMailbox  Type = 1
	TypeEmail    Type = 2
	TypeThread   Type = 3
	TypeIdentity Type = 4

	TypeEmailSubmission Type = 5
)

// defaultTombstones is how many destroyed objects of one type the log keeps
// track of. Beyond that the oldest are forgotten, and a client whose state
// is older than they are is told to start over. A full resync is cheap next
// to a log that grows without end.
const defaultTombstones = 10000

// defaultMaxChanges is how many changes Changes returns when the caller
// sets no limit.
const defaultMaxChanges = 5000

// ErrCannotCalculate is returned by Changes for a state it cannot work
// from: one from an index that has since been built again, one older than
// what the log remembers, or one that was never issued.
var ErrCannotCalculate = errors.New("cannot calculate changes from that state")

// Changes is what has happened to objects of one type since a state.
type Changes struct {
	OldState, NewState string

	// HasMore reports that the list stops short, and that a call from
	// NewState will return more.
	HasMore bool

	Created, Updated, Destroyed []string
}

// state turns a position in the log into a state string.
func (s *Store) state(position int64) string {
	return s.generation + "." + strconv.FormatInt(position, 10)
}

// position reads a state string made by state.
func (s *Store) position(state string) (int64, bool) {
	gen, num, ok := strings.Cut(state, ".")
	if !ok || gen != s.generation {
		return 0, false
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != num {
		return 0, false
	}
	return n, true
}

// State returns the current state for objects of type t.
func (a *Account) State(ctx context.Context, t Type) (string, error) {
	var state string
	err := a.st.read(ctx, func(tx *sql.Tx) (err error) {
		state, err = a.stateIn(ctx, tx, t)
		return err
	})
	return state, err
}

// stateIn returns the state for type t as tx sees it: the position of the
// latest change to an object of that type.
func (a *Account) stateIn(ctx context.Context, tx *sql.Tx, t Type) (string, error) {
	var latest int64
	err := tx.QueryRowContext(ctx, "SELECT coalesce(max(changed), 0) FROM changes WHERE account = ? AND type = ?", a.key, t).Scan(&latest)
	if err != nil {
		return "", err
	}
	return a.st.state(latest), nil
}

// Changes returns what has happened to objects of type t since the state
// since, at most max of them. max of zero or less leaves the number to the
// index.
//
// The log keeps only the latest change to each object, so an answer that
// is cut short has to be cut with care. Each object is listed at the
// position where the client first needs to hear of it: where it was created,
// if that was after since, and where it last changed otherwise. An answer
// that stops at some position has then told the client of every object
// created up to there, so that a later answer may call any of them updated
// or destroyed.
func (a *Account) Changes(ctx context.Context, t Type, since string, max int) (*Changes, error) {
	from, ok := a.st.position(since)
	if !ok {
		return nil, ErrCannotCalculate
	}
	if max <= 0 {
		max = defaultMaxChanges
	}

	out := &Changes{OldState: since, Created: []string{}, Updated: []string{}, Destroyed: []string{}}
	err := a.st.read(ctx, func(tx *sql.Tx) error {
		var seq, horizon int64
		if err := tx.QueryRowContext(ctx, "SELECT seq FROM accounts WHERE account = ?", a.key).Scan(&seq); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, "SELECT position FROM horizons WHERE account = ? AND type = ?", a.key, t).Scan(&horizon)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if from < horizon || from > seq {
			return ErrCannotCalculate
		}

		// Each object is heard of at its creation or at its latest change,
		// and every position belongs to one change to one object, so no
		// two objects are heard of at the same position. The objects are
		// read in two halves, each in the order of an index, and taken in
		// turn by where they are heard of: the objects created since, by
		// creation, and the others, by their latest change. Sorting the
		// two together instead would read every change since, for each
		// page, however small.
		//
		// The created ones are read first, up to the one that makes one
		// more to list than the page holds. The page ends before it, so
		// none of the others after it are needed.
		var made []logEntry
		upto := int64(math.MaxInt64)
		rows, err := tx.QueryContext(ctx, changesCreated, a.key, t, from)
		if err != nil {
			return err
		}
		listed := 0
		for rows.Next() {
			var e logEntry
			if err := rows.Scan(&e.id, &e.created, &e.changed, &e.destroyed); err != nil {
				rows.Close()
				return err
			}
			made = append(made, e)
			if !e.destroyed {
				if listed++; listed > max {
					upto = e.created
					break
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		reached := from // the position the answer covers up to
		latest := from  // the latest change among all those listed
		count := 0
		// take adds one object, heard of at the position heard, to the
		// answer, and reports whether the answer is full.
		take := func(e logEntry, heard int64) bool {
			// Each change has a position of its own, so the answer can stop
			// after any one of them.
			if count == max {
				out.HasMore = true
				return true
			}
			reached, latest = heard, max64(latest, e.changed)
			switch {
			case e.created > from && e.destroyed:
				return false // came and went in between: the client never saw it
			case e.created > from:
				out.Created = append(out.Created, e.id)
			case e.destroyed:
				out.Destroyed = append(out.Destroyed, e.id)
			default:
				out.Updated = append(out.Updated, e.id)
			}
			count++
			return false
		}

		rows, err = tx.QueryContext(ctx, changesChanged, a.key, t, from, upto)
		if err != nil {
			return err
		}
		defer rows.Close()
		next, full := 0, false
		for !full && rows.Next() {
			e := logEntry{}
			if err := rows.Scan(&e.id, &e.created, &e.changed, &e.destroyed); err != nil {
				return err
			}
			for ; !full && next < len(made) && made[next].created < e.changed; next++ {
				full = take(made[next], made[next].created)
			}
			if !full {
				full = take(e, e.changed)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for ; !full && next < len(made); next++ {
			full = take(made[next], made[next].created)
		}
		if out.HasMore {
			out.NewState = a.st.state(reached)
		} else {
			// Everything is listed, as of its latest change.
			out.NewState = a.st.state(latest)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// The two halves of Changes. changesCreated lists the objects of type ?2
// created after position ?3, by creation, and changesChanged the others
// that changed after it, up to position ?4, by their latest change.
const (
	changesCreated = `SELECT id, created, changed, destroyed FROM changes
WHERE account = ?1 AND type = ?2 AND created > ?3 ORDER BY created`
	changesChanged = `SELECT id, created, changed, destroyed FROM changes
WHERE account = ?1 AND type = ?2 AND changed > ?3 AND changed <= ?4 AND created <= ?3 ORDER BY changed`
)

// logEntry is an object's row in the change log.
type logEntry struct {
	id               string
	created, changed int64
	destroyed        bool
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// change is what happened to an object.
type change int

const (
	created change = iota
	updated
	destroyed
)

// txn is one write to an account's part of the index. It hands out
// positions in the change log as it records changes.
type txn struct {
	a   *Account
	ctx context.Context
	tx  *sql.Tx
	seq int64

	// began is where the log stood when the write began.
	began int64

	// mailboxes whose contents changed, which counts as a change to the
	// mailbox itself because its counts are part of it. Each is recorded
	// once, when the write is finished.
	touched map[string]bool

	// threads that may have gained or lost their last unread message. A
	// mailbox's unread threads count those with a message in it and an
	// unread one anywhere, so every mailbox holding one of their messages
	// counts as touched.
	threads map[string]bool

	// destroys holds the types an object of which was destroyed in this
	// write, which are the only ones that can now have too many destroyed
	// objects in the log.
	destroys map[Type]bool
}

// begin starts a write, reading where the change log stands.
func (a *Account) begin(ctx context.Context, tx *sql.Tx) (*txn, error) {
	t := &txn{a: a, ctx: ctx, tx: tx, touched: make(map[string]bool), threads: make(map[string]bool), destroys: make(map[Type]bool)}
	if err := tx.QueryRowContext(ctx, "SELECT seq FROM accounts WHERE account = ?", a.key).Scan(&t.seq); err != nil {
		return nil, err
	}
	t.began = t.seq
	return t, nil
}

// record notes a change to an object at the next position in the log.
func (t *txn) record(typ Type, id string, what change) error {
	t.seq++
	var err error
	switch what {
	case created:
		_, err = t.tx.ExecContext(t.ctx,
			"INSERT INTO changes (account, type, id, created, changed) VALUES (?, ?, ?, ?, ?)",
			t.a.key, typ, id, t.seq, t.seq)
	case updated:
		_, err = t.tx.ExecContext(t.ctx,
			"UPDATE changes SET changed = ? WHERE account = ? AND type = ? AND id = ?",
			t.seq, t.a.key, typ, id)
	case destroyed:
		_, err = t.tx.ExecContext(t.ctx,
			"UPDATE changes SET changed = ?, destroyed = 1 WHERE account = ? AND type = ? AND id = ?",
			t.seq, t.a.key, typ, id)
		t.destroys[typ] = true
	}
	return err
}

// touch notes that a mailbox's contents changed.
func (t *txn) touch(mailbox string) { t.touched[mailbox] = true }

// touchThread notes that an unread message of a thread came, went, or was
// read, or that a message of it became unread.
func (t *txn) touchThread(thread string) { t.threads[thread] = true }

// threadMailboxes lists the mailboxes that hold a message of any of the
// threads in the JSON list ?2. Left to itself, SQLite reads the account's
// whole index for counts instead, which holds the mailbox and spares it a
// sort, but grows with the mailbox.
const threadMailboxes = `SELECT DISTINCT mailbox FROM emails INDEXED BY emails_by_thread
WHERE account = ?1 AND thread IN (SELECT value FROM json_each(?2))`

// finish records the touched mailboxes, forgets the oldest destroyed
// objects if there are too many, and saves the position reached.
func (t *txn) finish() error {
	if len(t.threads) > 0 {
		// One statement for the whole write: a first sync brings in
		// messages by the hundred, most of them unread.
		rows, err := t.tx.QueryContext(t.ctx, threadMailboxes, t.a.key, jsonList(slices.Collect(maps.Keys(t.threads))))
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			t.touch(id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for id := range t.touched {
		var exists bool
		err := t.tx.QueryRowContext(t.ctx,
			"SELECT EXISTS (SELECT 1 FROM changes WHERE account = ? AND type = ? AND id = ? AND destroyed = 0)",
			t.a.key, TypeMailbox, id).Scan(&exists)
		if err != nil {
			return err
		}
		if exists {
			if err := t.record(TypeMailbox, id, updated); err != nil {
				return err
			}
		}
	}
	for typ := range t.destroys {
		if err := t.prune(typ); err != nil {
			return err
		}
	}
	_, err := t.tx.ExecContext(t.ctx, "UPDATE accounts SET seq = ? WHERE account = ?", t.seq, t.a.key)
	return err
}

// The two statements of prune. Both name "destroyed = 1" outright, which
// is what lets them use the index over destroyed objects instead of reading
// the whole log.
//
// The object created last is kept even when destroyed, since the delivery
// state is where the latest message was created (see States), and would
// otherwise go back to an older message, as if one had arrived. It is
// behind the horizon, so no answer lists it, and it goes in a later
// pruning, once another object has been created.
const (
	pruneFind   = "SELECT changed FROM changes WHERE account = ? AND type = ? AND destroyed = 1 ORDER BY changed DESC LIMIT 1 OFFSET ?"
	pruneForget = `DELETE FROM changes WHERE account = ?1 AND type = ?2 AND destroyed = 1 AND changed <= ?3
AND created < (SELECT max(created) FROM changes WHERE account = ?1 AND type = ?2)`
)

// prune forgets destroyed objects of type typ beyond the number the store
// keeps, oldest first, and moves the horizon past them.
func (t *txn) prune(typ Type) error {
	var cut sql.NullInt64
	err := t.tx.QueryRowContext(t.ctx, pruneFind, t.a.key, typ, t.a.st.tombstones).Scan(&cut)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, pruneForget, t.a.key, typ, cut.Int64); err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx,
		`INSERT INTO horizons (account, type, position) VALUES (?, ?, ?)
		 ON CONFLICT (account, type) DO UPDATE SET position = max(position, excluded.position)`,
		t.a.key, typ, cut.Int64)
	return err
}
