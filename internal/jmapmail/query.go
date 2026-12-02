package jmapmail

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

// maxQueryLimit is the most ids one Email/query returns. A client that
// asks for more is told so and pages.
const maxQueryLimit = 10000

type queryArgs struct {
	AccountID       string          `json:"accountId"`
	Filter          json.RawMessage `json:"filter"`
	Sort            []sortArg       `json:"sort"`
	Position        int             `json:"position"`
	Anchor          *string         `json:"anchor"`
	AnchorOffset    int             `json:"anchorOffset"`
	Limit           *int            `json:"limit"`
	CalculateTotal  bool            `json:"calculateTotal"`
	CollapseThreads bool            `json:"collapseThreads"`
}

type sortArg struct {
	Property    string `json:"property"`
	IsAscending *bool  `json:"isAscending"`
	Keyword     string `json:"keyword"`
	Collation   string `json:"collation"`
}

// condition is a JMAP Email FilterCondition (RFC 8621, 4.4.1).
type condition struct {
	InMailbox               *string    `json:"inMailbox"`
	InMailboxOtherThan      []string   `json:"inMailboxOtherThan"`
	Before                  *time.Time `json:"before"`
	After                   *time.Time `json:"after"`
	MinSize                 *int64     `json:"minSize"`
	MaxSize                 *int64     `json:"maxSize"`
	AllInThreadHaveKeyword  *string    `json:"allInThreadHaveKeyword"`
	SomeInThreadHaveKeyword *string    `json:"someInThreadHaveKeyword"`
	NoneInThreadHaveKeyword *string    `json:"noneInThreadHaveKeyword"`
	HasKeyword              *string    `json:"hasKeyword"`
	NotKeyword              *string    `json:"notKeyword"`
	HasAttachment           *bool      `json:"hasAttachment"`
	Text                    *string    `json:"text"`
	From                    *string    `json:"from"`
	To                      *string    `json:"to"`
	Cc                      *string    `json:"cc"`
	Bcc                     *string    `json:"bcc"`
	Subject                 *string    `json:"subject"`
	Body                    *string    `json:"body"`
	Header                  []string   `json:"header"`
}

// conditionFields are the names a condition may have, those of condition.
var conditionFields = func() map[string]bool {
	out := map[string]bool{}
	t := reflect.TypeFor[condition]()
	for i := range t.NumField() {
		out[t.Field(i).Tag.Get("json")] = true
	}
	return out
}()

func unsupportedFilter(what string) error {
	return &jmap.MethodError{Type: "unsupportedFilter", Description: what}
}

func emailQuery(ctx context.Context, c *jmap.Call) (any, error) {
	var args queryArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if args.Limit != nil && *args.Limit < 0 {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "limit is negative"}
	}

	q, err := buildQuery(ctx, src, args.Filter, args.Sort, args.CollapseThreads)
	if err != nil {
		return nil, err
	}

	var (
		start, total int
		shown        []string
		state        string
	)
	if args.Anchor == nil && args.Position >= 0 {
		// The usual call, for a page from a position, needs only that
		// page read from the index.
		var w store.Window
		w, state, err = src.Index.QueryWindow(ctx, q, args.Position, pageLimit(args.Limit, maxQueryLimit), args.CalculateTotal)
		if err != nil {
			return nil, err
		}
		start, shown, total = w.Position, w.IDs, w.Total
	} else {
		// An anchor has to be found, and a position from the end needs
		// the number of results: both work on the whole list.
		var ids []string
		ids, state, err = src.Index.Query(ctx, q)
		if err != nil {
			return nil, err
		}
		start, shown, err = page(ids, args.Position, args.Anchor, args.AnchorOffset, args.Limit, maxQueryLimit)
		if err != nil {
			return nil, err
		}
		total = len(ids)
	}
	out := map[string]any{
		"accountId":           args.AccountID,
		"queryState":          state,
		"canCalculateChanges": true,
		"position":            start,
		"ids":                 shown,
	}
	if args.CalculateTotal {
		out["total"] = total
	}
	if args.Limit == nil || *args.Limit > maxQueryLimit {
		out["limit"] = maxQueryLimit
	}
	return out, nil
}

// page returns the stretch of a query's results that a call asks for, and
// where in the results it starts (RFC 8620, 5.5). It starts at position,
// counted back from the end if negative, or at the anchor, moved by
// anchorOffset, and holds at most limit ids if limit is given, and at most
// most if that is above zero. A client may send any number for any of
// them: nothing here is added up before it has been brought within the
// length of the results.
func page(ids []string, position int, anchor *string, anchorOffset int, limit *int, most int) (int, []string, error) {
	if limit != nil && *limit < 0 {
		return 0, nil, &jmap.MethodError{Type: "invalidArguments", Description: "limit is negative"}
	}
	total := len(ids)
	start := position
	switch {
	case anchor != nil:
		i := slices.Index(ids, *anchor)
		if i < 0 {
			return 0, nil, &jmap.MethodError{Type: "anchorNotFound"}
		}
		start = i + max(-total, min(anchorOffset, total))
	case start < 0:
		start += total
	}
	start = max(0, min(start, total))
	n := total - start
	if limit != nil {
		n = min(n, *limit)
	}
	if most > 0 {
		n = min(n, most)
	}
	return start, ids[start : start+n], nil
}

// pageLimit is the most ids page returns: limit if it is given, and no
// more than most, which is above zero. limit is not negative.
func pageLimit(limit *int, most int) int {
	if limit == nil {
		return most
	}
	return min(*limit, most)
}

// buildQuery turns the filter and sort of Email/query or queryChanges into
// a query of the index.
func buildQuery(ctx context.Context, src *Source, filter json.RawMessage, sorts []sortArg, collapse bool) (store.Query, error) {
	q := store.Query{CollapseThreads: collapse}
	for _, s := range sorts {
		if s.Property != "receivedAt" && s.Property != "sentAt" && s.Property != "size" {
			return q, &jmap.MethodError{Type: "unsupportedSort", Description: "messages can be sorted by receivedAt, sentAt and size"}
		}
		asc := true // the default, as RFC 8620 says
		if s.IsAscending != nil {
			asc = *s.IsAscending
		}
		q.Sort = append(q.Sort, store.Sort{Property: s.Property, Ascending: asc})
	}
	if len(filter) > 0 && string(filter) != "null" {
		f := &filterer{ctx: ctx, src: src}
		var err error
		if q.Filter, err = f.filter(filter, 0); err != nil {
			return q, err
		}
		if err := f.search(); err != nil {
			return q, err
		}
	}
	return q, nil
}

// filterer turns a JMAP filter into one for the index, asking the mail
// server about the conditions the index cannot check. The whole filter is
// read before the server is asked anything, so that one past the limits
// below costs the server nothing.
type filterer struct {
	ctx     context.Context
	src     *Source
	nodes   int       // operators and conditions read
	pending []pending // what the server is to be asked, in order
}

// pending is a condition the server is to be asked about, and where in
// the filter its answer goes.
type pending struct {
	criteria *imap.SearchCriteria
	onlyIn   string
	found    *store.Filter
}

// maxFilterDepth bounds how deeply operators may nest.
const maxFilterDepth = 16

// maxFilterSearches bounds how many conditions of one filter the mail
// server is asked about. Each is a search of every folder, one after the
// other, and a filter may otherwise hold as many as a request has room for.
// A search box that looks for each of a few words in a few places needs a
// dozen or two.
const maxFilterSearches = 32

// maxFilterNodes bounds how many operators and conditions one filter may
// hold. The index turns a filter into one SQL expression, and SQLite
// refuses one nested more than 1000 deep, which a long run of ORs is.
const maxFilterNodes = 256

func (f *filterer) filter(raw json.RawMessage, depth int) (store.Filter, error) {
	if f.nodes++; f.nodes > maxFilterNodes {
		return nil, unsupportedFilter(fmt.Sprintf("a filter may hold at most %d operators and conditions", maxFilterNodes))
	}
	op, fields, err := filterNode(raw, depth)
	if err != nil {
		return nil, err
	}
	if op != nil {
		out := store.Operator{Op: op.operator}
		for _, c := range op.conditions {
			sub, err := f.filter(c, depth+1)
			if err != nil {
				return nil, err
			}
			out.Conditions = append(out.Conditions, sub)
		}
		return out, nil
	}

	// A condition this server does not know would otherwise be left out,
	// and the filter match more than the client meant.
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if !conditionFields[name] {
			return nil, unsupportedFilter("no condition " + name)
		}
	}
	var c condition
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "the filter cannot be read"}
	}
	if c.HasAttachment != nil {
		return nil, unsupportedFilter("hasAttachment")
	}
	cond := store.Condition{InMailboxOtherThan: c.InMailboxOtherThan, MinSize: c.MinSize, MaxSize: c.MaxSize}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	cond.InMailbox = str(c.InMailbox)
	cond.HasKeyword, cond.NotKeyword = str(c.HasKeyword), str(c.NotKeyword)
	cond.AllInThreadHaveKeyword = str(c.AllInThreadHaveKeyword)
	cond.SomeInThreadHaveKeyword = str(c.SomeInThreadHaveKeyword)
	cond.NoneInThreadHaveKeyword = str(c.NoneInThreadHaveKeyword)
	if c.Before != nil {
		cond.Before = *c.Before
	}
	if c.After != nil {
		cond.After = *c.After
	}
	if c.InMailbox != nil && *c.InMailbox == "" {
		return store.IDSet{}, nil
	}

	// What the index cannot check, the server is asked.
	var criteria imap.SearchCriteria
	header := func(name string, v *string) {
		if v != nil {
			criteria.Header = append(criteria.Header, imap.SearchCriteriaHeaderField{Key: name, Value: *v})
		}
	}
	if c.Text != nil {
		criteria.Text = append(criteria.Text, *c.Text)
	}
	if c.Body != nil {
		criteria.Body = append(criteria.Body, *c.Body)
	}
	header("From", c.From)
	header("To", c.To)
	header("Cc", c.Cc)
	header("Bcc", c.Bcc)
	header("Subject", c.Subject)
	switch len(c.Header) {
	case 0:
	case 1:
		criteria.Header = append(criteria.Header, imap.SearchCriteriaHeaderField{Key: c.Header[0]})
	case 2:
		criteria.Header = append(criteria.Header, imap.SearchCriteriaHeaderField{Key: c.Header[0], Value: c.Header[1]})
	default:
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "header takes a name and at most one value"}
	}
	if len(criteria.Text)+len(criteria.Body)+len(criteria.Header) == 0 {
		return cond, nil
	}
	if len(f.pending) >= maxFilterSearches {
		return nil, unsupportedFilter(fmt.Sprintf("a filter may search the text of messages in at most %d conditions", maxFilterSearches))
	}
	both := []store.Filter{cond, nil} // the second is filled in by search
	f.pending = append(f.pending, pending{criteria: &criteria, onlyIn: cond.InMailbox, found: &both[1]})
	return store.Operator{Op: "AND", Conditions: both}, nil
}

// search asks the server about the conditions the filter holds that the
// index cannot check, and puts the answers in their places.
func (f *filterer) search() error {
	for _, p := range f.pending {
		found, err := f.searchFolders(p.criteria, p.onlyIn)
		if err != nil {
			return err
		}
		*p.found = found
	}
	return nil
}

// searchFolders asks the server which messages match, in one folder or in
// all, and returns their ids.
func (f *filterer) searchFolders(criteria *imap.SearchCriteria, onlyIn string) (store.IDSet, error) {
	boxes, err := f.src.Index.Mailboxes(f.ctx)
	if err != nil {
		return nil, err
	}
	ids := store.IDSet{}
	for _, b := range boxes {
		if !b.Selectable || b.UIDValidity == 0 || (onlyIn != "" && b.ID != onlyIn) {
			continue
		}
		uids, err := f.src.Reader.Search(f.ctx, b.Name, b.UIDValidity, criteria)
		if err != nil {
			if f.src.Stale != nil {
				f.src.Stale()
			}
			return nil, fromServer(fmt.Errorf("searching a folder: %w", err))
		}
		if len(uids) == 0 {
			continue
		}
		_, indexed, err := f.src.Index.Folder(f.ctx, b.Name)
		if err != nil {
			return nil, err
		}
		for _, uid := range uids {
			if e, ok := indexed[uid]; ok {
				ids = append(ids, e.ID)
			}
		}
	}
	return ids, nil
}
