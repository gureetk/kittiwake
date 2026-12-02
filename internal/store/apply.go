package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Batch is what a sync found on the mail server, to be written to the index
// in one go.
type Batch struct {
	// Folders, when not nil, lists every folder on the server. Folders the
	// index has that it leaves out are removed, along with their messages,
	// unless those messages turn up in another folder in the same batch.
	Folders []FolderInfo

	// Syncs brings folders up to date. A folder that is new to the index
	// must be in Folders.
	Syncs []FolderSync

	// Writes, when set, is what Account.Writes returned before the batch
	// was worked out. If a client's change has been recorded since, the
	// batch may undo it, and Apply writes nothing and returns ErrOverlap.
	// A batch that only adds new messages needs no such check.
	Writes WriteMark
}

// ErrOverlap is returned by Apply for a batch worked out before a client's
// change that has since been recorded. The sync has to read again.
var ErrOverlap = errors.New("store: a client changed messages while the batch was worked out")

// WriteMark marks a point in the run of a client's changes to an
// account's messages. The zero WriteMark marks none.
type WriteMark struct{ n uint64 }

// Writes returns a mark that a later Record moves on from. A sync takes it
// before it reads anything and passes it to Apply with what it read.
//
// A client's change goes to the mail server first and then to the index,
// at once, by Record. A sync that read the server before the change and
// the index after it would take the index being ahead for the server
// having changed back, and one that read both before would write what it
// found over the change. The mark lets Apply see both.
func (a *Account) Writes() WriteMark {
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	return WriteMark{a.st.writes[a.key] + 1}
}

// wrote moves the account's mark on. It is called inside the transaction
// that records a client's change, which no Apply can overlap.
func (a *Account) wrote() {
	a.st.mu.Lock()
	a.st.writes[a.key]++
	a.st.mu.Unlock()
}

// FolderInfo describes a folder on the server.
type FolderInfo struct {
	Name       string // the full IMAP name
	Delimiter  string // the hierarchy separator, or empty
	Role       string // the JMAP role, or empty
	Subscribed bool
	Selectable bool
}

// FolderSync is what changed in one folder.
type FolderSync struct {
	Name string

	// UIDValidity is the folder's current value. If it differs from the
	// one the index has, every message the index has for the folder counts
	// as gone, and Added has to list the folder's whole content.
	UIDValidity uint32

	// SyncedUID is the highest UID looked at, and ModSeq the folder's
	// HIGHESTMODSEQ, or zero.
	SyncedUID uint32
	ModSeq    uint64

	// Vanished lists the UIDs of messages no longer in the folder, Changed
	// the new flags of messages whose flags changed, and Added the messages
	// new to the folder.
	Vanished []uint32
	Changed  []FlagChange
	Added    []NewEmail
}

// FlagChange gives the flags a message has now.
type FlagChange struct {
	UID      uint32
	Flags    Flags
	Keywords []string
}

// NewEmail is a message found in a folder.
type NewEmail struct {
	UID      uint32
	Received time.Time
	Sent     time.Time // zero if the message has no Date header
	Size     int64
	Flags    Flags
	Keywords []string

	// MessageID is the message's Message-ID, and References the ones it
	// names as earlier in its conversation, from its References and
	// In-Reply-To fields. They place it in a thread, and let the index
	// recognise it when another client moves it to another folder.
	MessageID  string
	References []string

	// Header holds the header fields to keep, as they appear in the
	// message.
	Header []byte
}

// Apply writes a batch to the index.
//
// A message that leaves one folder and appears in another within the same
// batch keeps its id: that is a move. It is recognised by its Message-ID,
// size and header. Anything else that leaves the index is destroyed, and anything
// that arrives is new.
func (a *Account) Apply(ctx context.Context, b *Batch) error {
	var moved bool
	err := a.st.write(ctx, func(tx *sql.Tx) error {
		if b.Writes != (WriteMark{}) && a.Writes() != b.Writes {
			return ErrOverlap
		}
		t, err := a.begin(ctx, tx)
		if err != nil {
			return err
		}
		ap := &applier{txn: t, pool: make(map[poolKey][]pooled)}
		if err := ap.apply(b); err != nil {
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

// applier carries the work of one Apply.
type applier struct {
	*txn

	// byName maps every folder's IMAP name to its mailbox id.
	byName map[string]string

	// removed lists the mailboxes to delete once their messages have been
	// dealt with.
	removed []string

	// pool holds messages that have left a folder, until the end of the
	// batch shows whether they turned up elsewhere.
	pool    map[poolKey][]pooled
	pooledN int
	added   []addition

	// renumbered holds the mailboxes whose folders the server renumbered
	// in this batch.
	renumbered map[string]bool

	// places holds where clients saw each mailbox before a folder came or
	// went, which can move the mailboxes below it; nil if none did.
	places map[string]Place
}

type poolKey struct {
	hash string
	size int64
}

type pooled struct {
	id, mailbox, thread string
}

type addition struct {
	mailbox string
	email   NewEmail
}

func (ap *applier) apply(b *Batch) error {
	if err := ap.loadFolders(); err != nil {
		return err
	}
	if b.Folders != nil {
		if err := ap.applyFolders(b.Folders); err != nil {
			return err
		}
	}
	for i := range b.Syncs {
		if err := ap.applySync(&b.Syncs[i]); err != nil {
			return err
		}
	}
	for _, add := range ap.added {
		if err := ap.place(add); err != nil {
			return err
		}
	}
	if err := ap.destroyPooled(); err != nil {
		return err
	}
	for _, id := range ap.removed {
		if _, err := ap.tx.ExecContext(ap.ctx, "DELETE FROM mailboxes WHERE account = ? AND id = ?", ap.a.key, id); err != nil {
			return err
		}
		delete(ap.touched, id)
		if err := ap.record(TypeMailbox, id, destroyed); err != nil {
			return err
		}
	}
	if ap.places != nil {
		return ap.touchMoved(ap.places)
	}
	return nil
}

// touchMoved touches every mailbox that clients now see under another
// parent or by another name than in before.
func (t *txn) touchMoved(before map[string]Place) error {
	list, err := t.a.mailboxesIn(t.ctx, t.tx)
	if err != nil {
		return err
	}
	for id, p := range Places(list) {
		if old, ok := before[id]; ok && old != p {
			t.touch(id)
		}
	}
	return nil
}

func (ap *applier) loadFolders() error {
	list, err := ap.a.mailboxesIn(ap.ctx, ap.tx)
	if err != nil {
		return err
	}
	ap.byName = make(map[string]string, len(list))
	for _, m := range list {
		ap.byName[m.Name] = m.ID
	}
	return nil
}

// applyFolders makes the index's list of folders match the server's.
func (ap *applier) applyFolders(folders []FolderInfo) error {
	current, err := ap.a.mailboxesIn(ap.ctx, ap.tx)
	if err != nil {
		return err
	}
	byName := make(map[string]Mailbox, len(current))
	for _, m := range current {
		byName[m.Name] = m
	}
	reshaped := func() {
		if ap.places == nil {
			ap.places = Places(current)
		}
	}

	listed := make(map[string]bool, len(folders))
	for _, f := range folders {
		if f.Name == "" || listed[f.Name] {
			return fmt.Errorf("store: folder %q is listed twice or has no name", f.Name)
		}
		listed[f.Name] = true
		old, exists := byName[f.Name]
		if !exists {
			id := newID('m')
			_, err := ap.tx.ExecContext(ap.ctx,
				`INSERT INTO mailboxes (account, id, name_hash, name, delimiter, role, subscribed, selectable)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				ap.a.key, id, ap.a.st.seal.hash("folder", f.Name),
				ap.a.st.seal.seal([]byte(f.Name), ap.a.sealContext("mailboxes.name", id)),
				f.Delimiter, f.Role, f.Subscribed, f.Selectable)
			if err != nil {
				return err
			}
			ap.byName[f.Name] = id
			if err := ap.record(TypeMailbox, id, created); err != nil {
				return err
			}
			reshaped()
			continue
		}
		if old.Delimiter != f.Delimiter || old.Role != f.Role || old.Subscribed != f.Subscribed || old.Selectable != f.Selectable {
			_, err := ap.tx.ExecContext(ap.ctx,
				"UPDATE mailboxes SET delimiter = ?, role = ?, subscribed = ?, selectable = ? WHERE account = ? AND id = ?",
				f.Delimiter, f.Role, f.Subscribed, f.Selectable, ap.a.key, old.ID)
			if err != nil {
				return err
			}
			ap.touch(old.ID)
		}
	}

	for _, m := range current {
		if listed[m.Name] {
			continue
		}
		// Its messages may have gone to another folder, as when another
		// client renames one. They wait in the pool until that is clear.
		if err := ap.poolWhere("mailbox = ?", m.ID); err != nil {
			return err
		}
		ap.removed = append(ap.removed, m.ID)
		delete(ap.byName, m.Name)
		reshaped()
	}
	return nil
}

// applySync brings one folder up to date.
func (ap *applier) applySync(s *FolderSync) error {
	box, ok := ap.byName[s.Name]
	if !ok {
		return fmt.Errorf("store: sync of a folder the index does not have")
	}

	var oldValidity uint32
	if err := ap.tx.QueryRowContext(ap.ctx, "SELECT uidvalidity FROM mailboxes WHERE account = ? AND id = ?", ap.a.key, box).Scan(&oldValidity); err != nil {
		return err
	}
	if oldValidity != 0 && oldValidity != s.UIDValidity {
		// The server renumbered the folder. What the index has for it is
		// pooled, and comes back under the same ids as the folder's content
		// is added again.
		if err := ap.poolWhere("mailbox = ?", box); err != nil {
			return err
		}
		if ap.renumbered == nil {
			ap.renumbered = make(map[string]bool)
		}
		ap.renumbered[box] = true
	} else if len(s.Vanished) > 0 {
		if err := ap.poolWhere("mailbox = ? AND uid IN (SELECT value FROM json_each(?))", box, uidList(s.Vanished)); err != nil {
			return err
		}
	}

	for _, c := range s.Changed {
		var (
			id, thread string
			flags      Flags
			keywords   string
		)
		err := ap.tx.QueryRowContext(ap.ctx,
			"SELECT id, thread, flags, keywords FROM emails WHERE account = ? AND mailbox = ? AND uid = ?",
			ap.a.key, box, c.UID).Scan(&id, &thread, &flags, &keywords)
		if errors.Is(err, sql.ErrNoRows) {
			continue // not in the index, or pooled above
		}
		if err != nil {
			return err
		}
		if now := joinKeywords(c.Keywords); flags != c.Flags || keywords != now {
			if _, err := ap.tx.ExecContext(ap.ctx,
				"UPDATE emails SET flags = ?, keywords = ? WHERE account = ? AND id = ?",
				c.Flags, now, ap.a.key, id); err != nil {
				return err
			}
			if err := ap.record(TypeEmail, id, updated); err != nil {
				return err
			}
			ap.touch(box)
			if flags.unread() != c.Flags.unread() {
				ap.touchThread(thread)
			}
		}
	}

	for _, e := range s.Added {
		ap.added = append(ap.added, addition{mailbox: box, email: e})
	}

	_, err := ap.tx.ExecContext(ap.ctx,
		"UPDATE mailboxes SET uidvalidity = ?, synced_uid = ?, modseq = ? WHERE account = ? AND id = ?",
		s.UIDValidity, s.SyncedUID, s.ModSeq, ap.a.key, box)
	return err
}

// poolWhere takes the messages matching a condition out of their folders
// and into the pool. Their UIDs are set to distinct negative numbers, which
// no real message has, so that new messages can take the places they held.
func (ap *applier) poolWhere(cond string, args ...any) error {
	rows, err := ap.tx.QueryContext(ap.ctx,
		"SELECT id, mailbox, thread, size, flags, message_hash FROM emails WHERE account = ? AND uid > 0 AND "+cond,
		append([]any{ap.a.key}, args...)...)
	if err != nil {
		return err
	}
	var found []struct {
		p    pooled
		key  poolKey
		hash bool
	}
	for rows.Next() {
		var (
			p     pooled
			size  int64
			flags Flags
			hash  []byte
		)
		if err := rows.Scan(&p.id, &p.mailbox, &p.thread, &size, &flags, &hash); err != nil {
			rows.Close()
			return err
		}
		found = append(found, struct {
			p    pooled
			key  poolKey
			hash bool
		}{p, poolKey{string(hash), size}, hash != nil})
		// Whether it is destroyed or turns up elsewhere with other flags
		// is clear only at the end, so an unread one counts as gone.
		if flags.unread() {
			ap.touchThread(p.thread)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, f := range found {
		ap.pooledN++
		if _, err := ap.tx.ExecContext(ap.ctx, "UPDATE emails SET uid = ? WHERE account = ? AND id = ?", -ap.pooledN, ap.a.key, f.p.id); err != nil {
			return err
		}
		// A message without a Message-ID cannot be recognised elsewhere, so
		// it goes under a key that nothing new will match.
		key := f.key
		if !f.hash {
			key = poolKey{hash: "\x00" + f.p.id}
		}
		ap.pool[key] = append(ap.pool[key], f.p)
		ap.touch(f.p.mailbox)
	}
	return nil
}

// place puts a new message in the index: as a pooled message that has
// moved, if it is one, and otherwise as a new one.
func (ap *applier) place(add addition) error {
	e := add.email
	if e.UID == 0 {
		return errors.New("store: a message without a UID")
	}
	var indexed bool
	if err := ap.tx.QueryRowContext(ap.ctx,
		"SELECT EXISTS (SELECT 1 FROM emails WHERE account = ? AND mailbox = ? AND uid = ?)",
		ap.a.key, add.mailbox, e.UID).Scan(&indexed); err != nil {
		return err
	}
	if indexed {
		return nil // already there; a sync that read the folder twice
	}
	hash := ap.a.hashMessageID(e.MessageID)
	keywords := joinKeywords(e.Keywords)
	ap.touch(add.mailbox)

	if hash != nil {
		key := poolKey{string(hash), e.Size}
		pick, err := ap.recognise(ap.pool[key], add)
		if err != nil {
			return err
		}
		if pick >= 0 {
			// Moved.
			p := ap.pool[key][pick]
			ap.pool[key] = slices.Delete(ap.pool[key], pick, pick+1)
			_, err := ap.tx.ExecContext(ap.ctx,
				"UPDATE emails SET mailbox = ?, uid = ?, flags = ?, keywords = ? WHERE account = ? AND id = ?",
				add.mailbox, e.UID, e.Flags, keywords, ap.a.key, p.id)
			if err != nil {
				return err
			}
			if e.Flags.unread() {
				ap.touchThread(p.thread)
			}
			return ap.record(TypeEmail, p.id, updated)
		}
	}

	thread, isNew, err := ap.assignThread(hash, e.References)
	if err != nil {
		return err
	}
	id := newID('e')
	var sent any
	if !e.Sent.IsZero() {
		sent = e.Sent.Unix()
	}
	var msgHash any
	if hash != nil {
		msgHash = hash
	}
	res, err := ap.tx.ExecContext(ap.ctx,
		`INSERT INTO emails (account, id, mailbox, uid, thread, received, sent, size, flags, keywords, message_hash)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (account, mailbox, uid) DO NOTHING`,
		ap.a.key, id, add.mailbox, e.UID, thread, e.Received.Unix(), sent, e.Size, e.Flags, keywords, msgHash)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return nil // cannot happen after the check above, but costs nothing
	}
	if _, err := ap.tx.ExecContext(ap.ctx, "INSERT INTO email_content (account, id, header) VALUES (?, ?, ?)",
		ap.a.key, id, ap.a.st.seal.seal(e.Header, ap.a.sealContext(sealedHeader, id))); err != nil {
		return err
	}
	if err := ap.record(TypeEmail, id, created); err != nil {
		return err
	}
	if e.Flags.unread() {
		ap.touchThread(thread)
	}
	if isNew {
		return ap.record(TypeThread, thread, created)
	}
	return ap.record(TypeThread, thread, updated)
}

// recognise returns which of the pooled messages with the new message's
// Message-ID and size is the new message, or -1 if none is.
//
// A message keeps its UID for as long as it stays in a folder, unless the
// folder is renumbered, so one that left a folder that was not is not back
// in it: what took its place, as a draft saved again does, is another
// message. A candidate from the same folder is the likelier one when the
// folder was renumbered; otherwise the oldest pooled. Either way it has to
// have the same header as the new message, or the index would go on
// showing the subject and preview of the message that left.
func (ap *applier) recognise(candidates []pooled, add addition) (int, error) {
	var order []int
	if ap.renumbered[add.mailbox] {
		for i, c := range candidates {
			if c.mailbox == add.mailbox {
				order = append(order, i)
			}
		}
	}
	for i, c := range candidates {
		if c.mailbox != add.mailbox {
			order = append(order, i)
		}
	}
	for _, i := range order {
		id := candidates[i].id
		var sealed []byte
		if err := ap.tx.QueryRowContext(ap.ctx, "SELECT header FROM email_content WHERE account = ? AND id = ?",
			ap.a.key, id).Scan(&sealed); err != nil {
			return -1, err
		}
		header, err := ap.a.st.seal.open(sealed, ap.a.sealContext(sealedHeader, id))
		if err != nil {
			return -1, err
		}
		if bytes.Equal(header, add.email.Header) {
			return i, nil
		}
	}
	return -1, nil
}

// assignThread finds the thread a message belongs to by its own Message-ID
// and the ones it refers to, or starts a new one. Every one of those
// Message-IDs then points at the thread.
//
// Threads are never merged: a thread id is fixed for the life of a message.
// When a message links two existing threads, it joins the one found first,
// trying its own Message-ID, then the ones it names from the most recent
// back.
func (ap *applier) assignThread(own []byte, refs []string) (thread string, isNew bool, err error) {
	keys := make([][]byte, 0, len(refs)+1)
	if own != nil {
		keys = append(keys, own)
	}
	for i := len(refs) - 1; i >= 0; i-- {
		if h := ap.a.hashMessageID(refs[i]); h != nil && !slices.ContainsFunc(keys, func(k []byte) bool { return string(k) == string(h) }) {
			keys = append(keys, h)
		}
	}

	for _, k := range keys {
		var found string
		err := ap.tx.QueryRowContext(ap.ctx,
			`SELECT r.thread FROM thread_refs r
			 WHERE r.account = ? AND r.ref_hash = ?
			   AND EXISTS (SELECT 1 FROM emails e WHERE e.account = r.account AND e.thread = r.thread)`,
			ap.a.key, k).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		thread = found
		break
	}
	if thread == "" {
		thread, isNew = newID('t'), true
	}

	for _, k := range keys {
		// A Message-ID already placed in a living thread stays there. One
		// that pointed at a thread with nothing left in it moves over.
		_, err := ap.tx.ExecContext(ap.ctx,
			`INSERT INTO thread_refs (account, ref_hash, thread) VALUES (?, ?, ?)
			 ON CONFLICT (account, ref_hash) DO UPDATE SET thread = excluded.thread
			 WHERE NOT EXISTS (SELECT 1 FROM emails e WHERE e.account = thread_refs.account AND e.thread = thread_refs.thread)`,
			ap.a.key, k, thread)
		if err != nil {
			return "", false, err
		}
	}
	return thread, isNew, nil
}

// destroyPooled removes the messages that left their folder and did not
// turn up anywhere else.
func (ap *applier) destroyPooled() error {
	threads := make(map[string]bool)
	for _, list := range ap.pool {
		for _, p := range list {
			if _, err := ap.tx.ExecContext(ap.ctx, "DELETE FROM emails WHERE account = ? AND id = ?", ap.a.key, p.id); err != nil {
				return err
			}
			if err := ap.record(TypeEmail, p.id, destroyed); err != nil {
				return err
			}
			threads[p.thread] = true
		}
	}
	for thread := range threads {
		var alive bool
		if err := ap.tx.QueryRowContext(ap.ctx,
			"SELECT EXISTS (SELECT 1 FROM emails WHERE account = ? AND thread = ?)", ap.a.key, thread).Scan(&alive); err != nil {
			return err
		}
		if alive {
			if err := ap.record(TypeThread, thread, updated); err != nil {
				return err
			}
			continue
		}
		if _, err := ap.tx.ExecContext(ap.ctx, "DELETE FROM thread_refs WHERE account = ? AND thread = ?", ap.a.key, thread); err != nil {
			return err
		}
		if err := ap.record(TypeThread, thread, destroyed); err != nil {
			return err
		}
	}
	return nil
}

// joinKeywords puts keywords in the form the index keeps them in. The
// system keywords are left out, since Flags holds those.
func joinKeywords(keywords []string) string {
	list := make([]string, 0, len(keywords))
	for _, k := range keywords {
		k = strings.ToLower(k)
		if _, system := SystemKeywords[k]; system {
			continue
		}
		if k != "" && !strings.ContainsAny(k, " \t\r\n") && !slices.Contains(list, k) {
			list = append(list, k)
		}
	}
	slices.Sort(list)
	return strings.Join(list, " ")
}

func uidList(uids []uint32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, uid := range uids {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprint(&b, uid)
	}
	b.WriteByte(']')
	return b.String()
}
