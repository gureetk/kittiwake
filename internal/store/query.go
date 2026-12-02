package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Filter selects messages. It is a Condition, an Operator joining other
// filters, or an IDSet.
type Filter interface{ filter() }

// Condition holds conditions on a message that the index can check itself.
// Every field that is set must hold; a Condition with nothing set matches
// every message.
type Condition struct {
	InMailbox          string   // in this mailbox
	InMailboxOtherThan []string // in a mailbox other than these

	// Before and After compare with when the server received the message:
	// before the one, at or after the other. Zero means not set.
	Before, After time.Time

	// MinSize and MaxSize bound the size: at least the one, less than the
	// other. Nil means not set.
	MinSize, MaxSize *int64

	HasKeyword string // has this keyword
	NotKeyword string // does not have this keyword

	// The thread conditions hold for a message whose thread has, in all,
	// some or none of its messages, the keyword, wherever those messages
	// are.
	AllInThreadHaveKeyword  string
	SomeInThreadHaveKeyword string
	NoneInThreadHaveKeyword string
}

// Operator joins filters with "AND", "OR" or "NOT", as in JMAP: NOT matches
// what none of its filters match.
type Operator struct {
	Op         string
	Conditions []Filter
}

// IDSet matches the messages with the given ids. It stands for conditions
// the index cannot check itself, such as a search of the text, which have to
// be worked out by asking the mail server.
type IDSet []string

func (Condition) filter() {}
func (Operator) filter()  {}
func (IDSet) filter()     {}

// Sort orders the messages a query returns, by a property: "receivedAt",
// "sentAt" or "size". Messages without a Date header sort as if sent when
// they were received.
type Sort struct {
	Property  string
	Ascending bool
}

// Query asks for the messages that match a filter, in an order.
type Query struct {
	Filter Filter // nil matches every message
	Sort   []Sort // nil sorts by receivedAt, newest first

	// CollapseThreads keeps only the first message of each thread.
	CollapseThreads bool
}

// ErrUnsupportedSort is returned by Query for an order the index cannot
// sort by, such as one on a sealed column.
var ErrUnsupportedSort = errors.New("unsupported sort")

// ErrUnsupportedFilter is returned by Query for a filter it does not know.
var ErrUnsupportedFilter = errors.New("unsupported filter")

// Query returns the ids of every message that matches, in order, and the
// state of the query, as of one moment.
//
// A query's state is not the state for messages: what a query returns
// depends on threads too, when they are collapsed, so its state is the
// latest change to either. It is a position in the same log, so it can be
// given to Changes for messages and for threads alike.
func (a *Account) Query(ctx context.Context, q Query) ([]string, string, error) {
	sel, err := a.selectFor(q)
	if err != nil {
		return nil, "", err
	}
	var (
		ids   []string
		state string
	)
	err = a.st.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, sel.query, sel.args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		seen := make(map[string]bool)
		for rows.Next() {
			var id, thread string
			if err := rows.Scan(&id, &thread); err != nil {
				return err
			}
			if q.CollapseThreads {
				if seen[thread] {
					continue
				}
				seen[thread] = true
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		state, err = a.queryState(ctx, tx)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, state, nil
}

// Window is a stretch of what a query returns.
type Window struct {
	// Position is where IDs start among all the results: the position
	// asked for, or the number of results if that is fewer.
	Position int
	IDs      []string

	// Total is the number of results, if it was asked for, and -1 if not.
	Total int
}

// QueryWindow returns what Query would, cut down to at most limit ids from
// position on, with the number of results if total is set. It reads only
// as far into the results as the window reaches, and counts them only when
// asked to, which for the first page of a large mailbox is most of the
// work spared.
func (a *Account) QueryWindow(ctx context.Context, q Query, position, limit int, total bool) (Window, string, error) {
	if position < 0 || limit < 0 {
		return Window{}, "", fmt.Errorf("query window from %d for %d", position, limit)
	}
	sel, err := a.selectFor(q)
	if err != nil {
		return Window{}, "", err
	}
	var (
		ids   []string
		n     = -1 // the number of results, if known
		state string
	)
	err = a.st.read(ctx, func(tx *sql.Tx) error {
		var err error
		if q.CollapseThreads {
			ids, n, err = collapsedWindow(ctx, tx, sel, position, limit)
		} else {
			ids, err = window(ctx, tx, sel, position, limit)
		}
		if err != nil {
			return err
		}
		// The window starts at position if the results reach that far, and
		// at their end if not. Unless their number is known, it takes
		// counting to tell, except from the start, when there are ids in
		// the window, or when threads were collapsed: their rows were read
		// until past position or to the end.
		reached := position == 0 || len(ids) > 0 || q.CollapseThreads
		if n < 0 && (total || !reached) {
			if n, err = sel.count(ctx, tx, q.CollapseThreads); err != nil {
				return err
			}
		}
		state, err = a.queryState(ctx, tx)
		return err
	})
	if err != nil {
		return Window{}, "", err
	}
	w := Window{Position: position, IDs: ids, Total: -1}
	if n >= 0 {
		w.Position = min(position, n)
	}
	if total {
		w.Total = n
	}
	if w.IDs == nil {
		w.IDs = []string{}
	}
	return w, state, nil
}

// window reads one stretch of the results, letting SQLite skip what comes
// before it and stop at its end.
func window(ctx context.Context, tx *sql.Tx, sel selection, position, limit int) ([]string, error) {
	rows, err := tx.QueryContext(ctx, sel.windowQuery(), append(slices.Clip(sel.args), limit, position)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// collapsedWindow reads the results in order, keeping the first message of
// each thread, until the window holds limit of them. Which of a thread's
// messages comes first is only known by reading in order from the start,
// so what comes before the window is read too. If the results run out
// first, it returns their number, which is then known; if not, -1.
func collapsedWindow(ctx context.Context, tx *sql.Tx, sel selection, position, limit int) ([]string, int, error) {
	rows, err := tx.QueryContext(ctx, sel.query, sel.args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var ids []string
	seen := make(map[string]bool)
	// Neither number is added to the other: a client may send any
	// position.
	for len(seen) < position || len(ids) < limit {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return nil, 0, err
			}
			return ids, len(seen), nil
		}
		var id, thread string
		if err := rows.Scan(&id, &thread); err != nil {
			return nil, 0, err
		}
		if seen[thread] {
			continue
		}
		if len(seen) >= position {
			ids = append(ids, id)
		}
		seen[thread] = true
	}
	return ids, -1, rows.Err()
}

// selection is the statement that lists the results of a query, in order,
// with its parameters.
type selection struct {
	where string // the condition on the emails of the account
	order string
	args  []any
	query string // SELECT id, thread FROM ... ORDER BY ...
}

func (a *Account) selectFor(q Query) (selection, error) {
	where := queryBuilder{account: a.key}
	if q.Filter != nil {
		if err := where.add(q.Filter); err != nil {
			return selection{}, err
		}
	} else {
		where.sql.WriteString("1")
	}
	order, err := orderBy(q.Sort)
	if err != nil {
		return selection{}, err
	}
	s := selection{
		where: "account = ? AND (" + where.sql.String() + ")",
		order: order,
		args:  append([]any{a.key}, where.args...),
	}
	s.query = "SELECT id, thread FROM emails WHERE " + s.where + " ORDER BY " + s.order
	return s, nil
}

// windowQuery is the statement for a stretch of the results, without
// threads collapsed, taking its limit and offset as the two parameters
// after those of the selection. It asks for the id alone, which the index
// of a folder by date holds, so that the rows it passes over on the way to
// the offset are not looked up in the table.
func (s selection) windowQuery() string {
	return "SELECT id FROM emails WHERE " + s.where + " ORDER BY " + s.order + " LIMIT ? OFFSET ?"
}

// count returns the number of results: of messages, or of threads when
// they are collapsed, since each thread that has a message among them
// gives exactly one.
func (s selection) count(ctx context.Context, tx *sql.Tx, threads bool) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, s.countQuery(threads), s.args...).Scan(&n)
	return n, err
}

func (s selection) countQuery(threads bool) string {
	what := "count(*)"
	if threads {
		what = "count(DISTINCT thread)"
	}
	return "SELECT " + what + " FROM emails WHERE " + s.where
}

// queryState is the state of every query, read in the transaction that
// read its results.
func (a *Account) queryState(ctx context.Context, tx *sql.Tx) (string, error) {
	// One lookup for each type: the latest of one type is the end of an
	// index, the latest of two is a walk through both.
	var latest int64
	if err := tx.QueryRowContext(ctx,
		`SELECT max((SELECT coalesce(max(changed), 0) FROM changes WHERE account = ?1 AND type = ?2),
		            (SELECT coalesce(max(changed), 0) FROM changes WHERE account = ?1 AND type = ?3))`,
		a.key, TypeEmail, TypeThread).Scan(&latest); err != nil {
		return "", err
	}
	return a.st.state(latest), nil
}

func orderBy(sorts []Sort) (string, error) {
	if len(sorts) == 0 {
		sorts = []Sort{{Property: "receivedAt"}}
	}
	var parts []string
	for _, s := range sorts {
		var col string
		switch s.Property {
		case "receivedAt":
			col = "received"
		case "sentAt":
			col = "coalesce(sent, received)"
		case "size":
			col = "size"
		default:
			return "", fmt.Errorf("%w: %s", ErrUnsupportedSort, s.Property)
		}
		if s.Ascending {
			parts = append(parts, col+" ASC")
		} else {
			parts = append(parts, col+" DESC")
		}
	}
	// The same query must always give the same order, also among messages
	// that are equal in everything asked for.
	parts = append(parts, "id ASC")
	return strings.Join(parts, ", "), nil
}

// queryBuilder writes a filter as an SQL condition with parameters. Column
// names come from this file only; every value is a parameter.
type queryBuilder struct {
	account int64
	sql     strings.Builder
	args    []any
}

func (b *queryBuilder) add(f Filter) error {
	switch f := f.(type) {
	case Condition:
		return b.condition(f)
	case *Condition:
		return b.condition(*f)
	case Operator:
		return b.operator(f)
	case *Operator:
		return b.operator(*f)
	case IDSet:
		b.sql.WriteString("id IN (SELECT value FROM json_each(?))")
		b.args = append(b.args, jsonList(f))
		return nil
	default:
		return ErrUnsupportedFilter
	}
}

func (b *queryBuilder) operator(op Operator) error {
	var join string
	switch op.Op {
	case "AND":
		join = " AND "
	case "OR", "NOT":
		join = " OR "
	default:
		return fmt.Errorf("%w: operator %q", ErrUnsupportedFilter, op.Op)
	}
	if len(op.Conditions) == 0 {
		// An empty AND or NOT holds for everything, an empty OR for nothing.
		if op.Op == "OR" {
			b.sql.WriteString("0")
		} else {
			b.sql.WriteString("1")
		}
		return nil
	}
	if op.Op == "NOT" {
		b.sql.WriteString("NOT ")
	}
	b.sql.WriteString("(")
	for i, c := range op.Conditions {
		if i > 0 {
			b.sql.WriteString(join)
		}
		b.sql.WriteString("(")
		if err := b.add(c); err != nil {
			return err
		}
		b.sql.WriteString(")")
	}
	b.sql.WriteString(")")
	return nil
}

func (b *queryBuilder) condition(c Condition) error {
	var terms []string
	term := func(sql string, args ...any) {
		terms = append(terms, sql)
		b.args = append(b.args, args...)
	}
	if c.InMailbox != "" {
		term("mailbox = ?", c.InMailbox)
	}
	if len(c.InMailboxOtherThan) > 0 {
		term("mailbox NOT IN (SELECT value FROM json_each(?))", jsonList(c.InMailboxOtherThan))
	}
	if !c.Before.IsZero() {
		term("received < ?", c.Before.Unix())
	}
	if !c.After.IsZero() {
		term("received >= ?", c.After.Unix())
	}
	if c.MinSize != nil {
		term("size >= ?", *c.MinSize)
	}
	if c.MaxSize != nil {
		term("size < ?", *c.MaxSize)
	}
	if c.HasKeyword != "" {
		sql, args := keywordTerm(c.HasKeyword)
		term(sql, args...)
	}
	if c.NotKeyword != "" {
		sql, args := keywordTerm(c.NotKeyword)
		term("NOT ("+sql+")", args...)
	}
	thread := func(keyword, form string) {
		if keyword == "" {
			return
		}
		sql, args := keywordTerm(keyword)
		term(strings.Replace(form, "%", sql, 1), append([]any{b.account}, args...)...)
	}
	thread(c.SomeInThreadHaveKeyword, "thread IN (SELECT thread FROM emails WHERE account = ? AND %)")
	thread(c.NoneInThreadHaveKeyword, "thread NOT IN (SELECT thread FROM emails WHERE account = ? AND %)")
	thread(c.AllInThreadHaveKeyword, "thread NOT IN (SELECT thread FROM emails WHERE account = ? AND NOT (%))")
	if len(terms) == 0 {
		b.sql.WriteString("1")
		return nil
	}
	b.sql.WriteString(strings.Join(terms, " AND "))
	return nil
}

// keywordTerm is the condition that a message has a keyword, whether it is
// kept as a system flag or among the others.
func keywordTerm(keyword string) (string, []any) {
	keyword = strings.ToLower(keyword)
	if flag, ok := SystemKeywords[keyword]; ok {
		return "flags & ? != 0", []any{int(flag)}
	}
	return "instr(' ' || keywords || ' ', ?) > 0", []any{" " + keyword + " "}
}

// SystemKeywords maps the JMAP keywords that stand for IMAP system flags to
// those flags.
var SystemKeywords = map[string]Flags{
	"$seen":     FlagSeen,
	"$flagged":  FlagFlagged,
	"$answered": FlagAnswered,
	"$draft":    FlagDraft,
}

// ValidKeyword reports whether k may be a keyword (RFC 8621, section
// 4.1.1): 1 to 255 visible ASCII characters other than ( ) { ] % * " and \.
func ValidKeyword(k string) bool {
	if len(k) == 0 || len(k) > 255 {
		return false
	}
	for i := 0; i < len(k); i++ {
		if c := k[i]; c <= ' ' || c >= 0x7f || strings.IndexByte(`(){]%*"\`, c) >= 0 {
			return false
		}
	}
	return true
}
