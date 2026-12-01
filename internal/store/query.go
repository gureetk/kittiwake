package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	where := queryBuilder{account: a.key}
	if q.Filter != nil {
		if err := where.add(q.Filter); err != nil {
			return nil, "", err
		}
	} else {
		where.sql.WriteString("1")
	}
	order, err := orderBy(q.Sort)
	if err != nil {
		return nil, "", err
	}

	var (
		ids   []string
		state string
	)
	err = a.st.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			"SELECT id, thread FROM emails WHERE account = ? AND ("+where.sql.String()+") ORDER BY "+order,
			append([]any{a.key}, where.args...)...)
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
		// One lookup for each type: the latest of one type is the end of
		// an index, the latest of two is a walk through both.
		var latest int64
		if err := tx.QueryRowContext(ctx,
			`SELECT max((SELECT coalesce(max(changed), 0) FROM changes WHERE account = ?1 AND type = ?2),
			            (SELECT coalesce(max(changed), 0) FROM changes WHERE account = ?1 AND type = ?3))`,
			a.key, TypeEmail, TypeThread).Scan(&latest); err != nil {
			return err
		}
		state = a.st.state(latest)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, state, nil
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
