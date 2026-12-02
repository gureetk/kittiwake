package jmapmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

// imapSystem names the IMAP flag behind each system keyword.
var imapSystem = map[string]string{"$seen": `\Seen`, "$flagged": `\Flagged`, "$answered": `\Answered`, "$draft": `\Draft`}

// setError is a JMAP SetError (RFC 8620, section 5.3), with the extra
// properties some types carry (RFC 8621, 7.5).
type setError struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Properties  []string `json:"properties,omitempty"`

	MaxSize           int64    `json:"maxSize,omitempty"`
	MaxRecipients     int      `json:"maxRecipients,omitempty"`
	InvalidRecipients []string `json:"invalidRecipients,omitempty"`
}

func invalidProperty(property, format string, args ...any) *setError {
	return &setError{Type: "invalidProperties", Properties: []string{property}, Description: fmt.Sprintf(format, args...)}
}

var (
	errNotFound = &setError{Type: "notFound"}
	readOnly    = &jmap.MethodError{Type: "accountReadOnly"}
)

// refused returns the SetError for a change the mail server declined, and
// nil for any other failure. A server that says no has answered: trying
// again later, which is what a client does with a server that could not be
// reached, would get the same answer for ever. what says what was asked of
// it, as in "add the message". The server's own explanation goes to the
// client, whose mailbox it is about, and nowhere else.
func refused(err error, what string) *setError {
	var r *imapread.Refusal
	if !errors.As(err, &r) {
		return nil
	}
	e := &setError{Type: "forbidden", Description: "the mail server would not " + what}
	switch r.Code {
	case imap.ResponseCodeOverQuota:
		e.Type = "overQuota"
	case imap.ResponseCodeTooBig:
		e.Type = "tooLarge"
	}
	if r.Text != "" {
		e.Description += ": " + r.Text
	}
	return e
}

// emailSetArgs are Email/set's arguments.
type emailSetArgs struct {
	AccountID string                                `json:"accountId"`
	IfInState *string                               `json:"ifInState"`
	Create    map[string]json.RawMessage            `json:"create"`
	Update    map[string]map[string]json.RawMessage `json:"update"`
	Destroy   []string                              `json:"destroy"`
}

// change is what an update asks of one message.
type change struct {
	email    store.Email
	keywords map[string]bool // the keywords it is to have
	mailbox  string          // the mailbox it is to be in
}

// emailSet is Email/set (RFC 8621, section 4.6). A message's keywords map
// to IMAP flags and its mailbox to its folder, so an update is a change of
// flags, a move, or both, and destroying a message deletes it from its
// folder for good. A message created is built as MIME from its properties
// and added to its folder (see create.go).
func emailSet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args emailSetArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if src.Writer == nil {
		return nil, readOnly
	}
	if len(args.Create)+len(args.Update)+len(args.Destroy) > limits.MaxObjectsInSet {
		return nil, &jmap.MethodError{Type: "requestTooLarge"}
	}
	oldState, err := src.Index.State(ctx, store.TypeEmail)
	if err != nil {
		return nil, err
	}
	if args.IfInState != nil && *args.IfInState != oldState {
		return nil, &jmap.MethodError{Type: "stateMismatch"}
	}
	boxes, err := src.Index.Mailboxes(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.Mailbox, len(boxes))
	for _, b := range boxes {
		byID[b.ID] = b
	}

	created := map[string]any{}
	notCreated := map[string]*setError{}
	for _, k := range slices.Sorted(maps.Keys(args.Create)) {
		obj, serr, err := createEmail(ctx, src, byID, args.Create[k], limits.MaxSizeUpload)
		if err != nil {
			return nil, fromServer(err)
		}
		if serr != nil {
			notCreated[k] = serr
			continue
		}
		created[k] = obj
		c.Created(k, obj["id"].(string))
	}

	// Look up every message named, by its id or creation id.
	ids := map[string]string{} // as given → resolved
	var wanted []string
	for id := range args.Update {
		if r, ok := c.ResolveID(id); ok {
			ids[id] = r
			wanted = append(wanted, r)
		}
	}
	for _, id := range args.Destroy {
		if r, ok := c.ResolveID(id); ok {
			ids[id] = r
			wanted = append(wanted, r)
		}
	}
	found, _, err := src.Index.Emails(ctx, wanted)
	if err != nil {
		return nil, err
	}
	emails := make(map[string]store.Email, len(found))
	for _, e := range found {
		emails[e.ID] = e
	}

	// A message also to be destroyed has its update checked, so that a bad
	// patch is still refused, but not carried out: moved first, it would be
	// destroyed where it no longer is, and live on where it went.
	destroying := map[string]bool{}
	for _, id := range args.Destroy {
		destroying[ids[id]] = true
	}
	w := &writer{ctx: ctx, src: src, boxes: byID, failed: map[string]*setError{}}
	var changes []change
	notUpdated := map[string]*setError{}
	for _, id := range slices.Sorted(maps.Keys(args.Update)) {
		e, ok := emails[ids[id]]
		if !ok {
			notUpdated[id] = errNotFound
			continue
		}
		ch, serr := planUpdate(e, args.Update[id], byID)
		if serr != nil {
			notUpdated[id] = serr
			continue
		}
		if !destroying[e.ID] {
			changes = append(changes, ch)
		}
	}
	var doomed []store.Email
	notDestroyed := map[string]*setError{}
	for _, id := range args.Destroy {
		e, ok := emails[ids[id]]
		if !ok {
			notDestroyed[id] = errNotFound
			continue
		}
		doomed = append(doomed, e)
	}

	runErr := w.run(changes, doomed)
	if err := src.Index.Record(ctx, &w.written); err != nil {
		return nil, err
	}
	if runErr != nil {
		// What was done is in the index; the client hears of it through
		// the change log once it asks again.
		return nil, fromServer(runErr)
	}

	updated := map[string]any{}
	for _, id := range slices.Sorted(maps.Keys(args.Update)) {
		if _, refused := notUpdated[id]; refused {
			continue
		}
		if serr, ok := w.failed[ids[id]]; ok {
			notUpdated[id] = serr
			continue
		}
		updated[id] = nil
	}
	destroyed := []string{}
	for _, id := range args.Destroy {
		if _, refused := notDestroyed[id]; refused {
			continue
		}
		if serr, ok := w.failed[ids[id]]; ok {
			notDestroyed[id] = serr
			continue
		}
		destroyed = append(destroyed, ids[id])
	}

	newState, err := src.Index.State(ctx, store.TypeEmail)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accountId":    args.AccountID,
		"oldState":     oldState,
		"newState":     newState,
		"created":      nullIfEmpty(created),
		"updated":      nullIfEmpty(updated),
		"destroyed":    nullIfEmptyList(destroyed),
		"notCreated":   nullIfEmpty(notCreated),
		"notUpdated":   nullIfEmpty(notUpdated),
		"notDestroyed": nullIfEmpty(notDestroyed),
	}, nil
}

// planUpdate works out what a patch asks of a message.
func planUpdate(e store.Email, patch map[string]json.RawMessage, boxes map[string]store.Mailbox) (change, *setError) {
	ch := change{email: e, keywords: keywords(e), mailbox: e.MailboxID}
	mailboxes := map[string]bool{e.MailboxID: true}
	whole := map[string]bool{}
	for _, path := range slices.Sorted(maps.Keys(patch)) {
		value := patch[path]
		prop, rest, deep := strings.Cut(path, "/")
		switch prop {
		case "keywords", "mailboxIds":
		default:
			return ch, invalidProperty(prop, "%s cannot be changed", prop)
		}
		if !deep {
			whole[prop] = true
			var set map[string]bool
			if err := json.Unmarshal(value, &set); err != nil || set == nil {
				return ch, invalidProperty(prop, "%s must be an object whose values are true", prop)
			}
			next := map[string]bool{}
			for k, v := range set {
				if !v {
					return ch, invalidProperty(prop, "%s must be an object whose values are true", prop)
				}
				next[k] = true
			}
			if prop == "keywords" {
				ch.keywords = map[string]bool{}
				for k := range next {
					ch.keywords[strings.ToLower(k)] = true
				}
				for k := range next {
					if !validKeyword(k) {
						return ch, invalidProperty(prop, "%q is not a valid keyword", k)
					}
				}
			} else {
				mailboxes = next
			}
			continue
		}
		if whole[prop] {
			return ch, &setError{Type: "invalidPatch", Description: prop + " is given whole and in part"}
		}
		key := strings.NewReplacer("~1", "/", "~0", "~").Replace(rest)
		if strings.Contains(rest, "/") {
			return ch, &setError{Type: "invalidPatch", Description: path + " goes too deep"}
		}
		var on bool
		switch {
		case bytes.Equal(bytes.TrimSpace(value), []byte("null")):
		case json.Unmarshal(value, &on) == nil && on:
		default:
			return ch, &setError{Type: "invalidPatch", Description: path + " must be true or null"}
		}
		if prop == "keywords" {
			key = strings.ToLower(key)
			if !validKeyword(key) {
				return ch, invalidProperty(prop, "%q is not a valid keyword", key)
			}
			setOrDelete(ch.keywords, key, on)
		} else {
			setOrDelete(mailboxes, key, on)
		}
	}

	switch len(mailboxes) {
	case 0:
		return ch, invalidProperty("mailboxIds", "a message has to be in a mailbox")
	case 1:
	default:
		return ch, &setError{Type: "tooManyMailboxes", Properties: []string{"mailboxIds"},
			Description: "a message is in one mailbox at a time here, as IMAP keeps it in one folder"}
	}
	for id := range mailboxes {
		b, ok := boxes[id]
		if !ok || !b.Selectable {
			return ch, invalidProperty("mailboxIds", "there is no mailbox %q to put a message in", id)
		}
		ch.mailbox = id
	}
	return ch, nil
}

func setOrDelete(m map[string]bool, k string, on bool) {
	if on {
		m[k] = true
	} else {
		delete(m, k)
	}
}

// validKeyword reports whether k may be a keyword (RFC 8621, section 4.1.1):
// 1 to 255 visible ASCII characters other than ( ) { ] % * " and \.
func validKeyword(k string) bool {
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

// writer carries out the changes of one Email/set on the server, and
// gathers what it did for the index.
type writer struct {
	ctx     context.Context
	src     *Source
	boxes   map[string]store.Mailbox
	written store.Written
	failed  map[string]*setError // by message id
}

// flagGroup is messages in one folder getting the same flags added and
// removed, which is one command.
type flagGroup struct {
	folder      string
	add, remove string // the flags, sorted and joined, as the key
}

// run makes the changes: flags first, then moves, then deletions. A
// message whose folder has changed on the server since the index last saw
// it fails as not found, and the folder is synced. Any other failure stops
// the run and is returned; what was done until then is in w.written.
func (w *writer) run(changes []change, doomed []store.Email) error {
	groups := map[flagGroup][]change{}
	for _, ch := range changes {
		add, remove := flagDiff(keywords(ch.email), ch.keywords)
		if len(add)+len(remove) == 0 {
			continue
		}
		k := flagGroup{folder: ch.email.MailboxID, add: strings.Join(add, " "), remove: strings.Join(remove, " ")}
		groups[k] = append(groups[k], ch)
	}
	for _, k := range sortedGroups(groups) {
		list := groups[k]
		box := w.boxes[k.folder]
		err := w.src.Writer.SetFlags(w.ctx, box.Name, box.UIDValidity, uidsOf(list), fields(k.add), fields(k.remove))
		if w.gone(err, box, list) || w.refused(err, list, "change the keywords") {
			continue
		}
		if err != nil {
			return err
		}
		for _, ch := range list {
			f, kw := indexFlags(ch.keywords)
			w.written.Flags = append(w.written.Flags, store.WrittenFlags{ID: ch.email.ID, Flags: f, Keywords: kw})
		}
	}

	type route struct{ from, to string }
	moves := map[route][]change{}
	for _, ch := range changes {
		if _, failed := w.failed[ch.email.ID]; !failed && ch.mailbox != ch.email.MailboxID {
			r := route{ch.email.MailboxID, ch.mailbox}
			moves[r] = append(moves[r], ch)
		}
	}
	routes := slices.Collect(maps.Keys(moves))
	sort.Slice(routes, func(i, j int) bool { return routes[i].from+routes[i].to < routes[j].from+routes[j].to })
	for _, r := range routes {
		list := moves[r]
		from, to := w.boxes[r.from], w.boxes[r.to]
		moved, err := w.src.Writer.Move(w.ctx, from.Name, from.UIDValidity, uidsOf(list), to.Name)
		switch {
		case w.gone(err, from, list):
			w.stale(to.Name) // it may be the one that is not as the index has it
			continue
		case w.refused(err, list, "move the message"):
			w.stale(from.Name, to.Name) // the refusal may have come after a copy was made
			continue
		}
		if err != nil {
			return err
		}
		if moved.UIDs == nil || to.UIDValidity == 0 || moved.UIDValidity != to.UIDValidity {
			// The server did not say where they went, or they went into a
			// folder the index does not have as it is now. A sync of both
			// folders finds them, and the index keeps their ids.
			w.stale(from.Name, to.Name)
			continue
		}
		for _, ch := range list {
			if uid, ok := moved.UIDs[ch.email.UID]; ok {
				w.written.Moves = append(w.written.Moves, store.WrittenMove{ID: ch.email.ID, Mailbox: to.ID, UIDValidity: moved.UIDValidity, UID: uid})
			} else {
				w.stale(from.Name, to.Name)
			}
		}
	}

	byFolder := map[string][]store.Email{}
	for _, e := range doomed {
		byFolder[e.MailboxID] = append(byFolder[e.MailboxID], e)
	}
	for _, id := range slices.Sorted(maps.Keys(byFolder)) {
		list := byFolder[id]
		box := w.boxes[id]
		uids := make([]uint32, len(list))
		as := make([]change, len(list))
		for i, e := range list {
			uids[i], as[i] = e.UID, change{email: e}
		}
		err := w.src.Writer.Delete(w.ctx, box.Name, box.UIDValidity, uids)
		if w.gone(err, box, as) || w.refused(err, as, "delete the message") {
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range list {
			w.written.Removed = append(w.written.Removed, e.ID)
		}
	}
	return nil
}

// gone handles a folder that is not as the index has it: renumbered,
// renamed or removed. The messages fail as not found and the folder is
// synced. It reports whether that was the case.
func (w *writer) gone(err error, box store.Mailbox, list []change) bool {
	if !errors.Is(err, imapread.ErrRenumbered) && !errors.Is(err, imapread.ErrNoFolder) {
		return false
	}
	for _, ch := range list {
		w.failed[ch.email.ID] = errNotFound
	}
	w.stale(box.Name)
	return true
}

// refused handles a change the mail server declined: the messages fail
// with its answer, and the rest of the call goes on. It reports whether
// that was the case.
func (w *writer) refused(err error, list []change, what string) bool {
	serr := refused(err, what)
	if serr == nil {
		return false
	}
	for _, ch := range list {
		w.failed[ch.email.ID] = serr
	}
	return true
}

// stale asks for folders to be synced soon.
func (w *writer) stale(folders ...string) {
	for _, f := range folders {
		if w.src.Changed != nil {
			w.src.Changed(f)
		}
	}
}

// flagDiff returns the IMAP flags to add and to remove to go from one set
// of keywords to another, each sorted.
func flagDiff(before, after map[string]bool) (add, remove []string) {
	for k := range after {
		if !before[k] {
			add = append(add, imapFlag(k))
		}
	}
	for k := range before {
		if !after[k] {
			remove = append(remove, imapFlag(k))
		}
	}
	slices.Sort(add)
	slices.Sort(remove)
	return add, remove
}

func imapFlag(keyword string) string {
	if f, ok := imapSystem[keyword]; ok {
		return f
	}
	return keyword
}

// indexFlags splits keywords the way the index keeps them.
func indexFlags(kw map[string]bool) (store.Flags, []string) {
	var flags store.Flags
	others := []string{}
	for k := range kw {
		if f, ok := store.SystemKeywords[k]; ok {
			flags |= f
		} else {
			others = append(others, k)
		}
	}
	slices.Sort(others)
	return flags, others
}

func uidsOf(list []change) []uint32 {
	uids := make([]uint32, len(list))
	for i, ch := range list {
		uids[i] = ch.email.UID
	}
	return uids
}

func fields(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, " ")
}

func sortedGroups(groups map[flagGroup][]change) []flagGroup {
	keys := slices.Collect(maps.Keys(groups))
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		return a.folder+"\x00"+a.add+"\x00"+a.remove < b.folder+"\x00"+b.add+"\x00"+b.remove
	})
	return keys
}

func nullIfEmpty[V any](m map[string]V) any {
	if len(m) == 0 {
		return nil
	}
	return m
}

func nullIfEmptyList(list []string) any {
	if len(list) == 0 {
		return nil
	}
	return list
}
