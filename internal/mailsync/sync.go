// Package mailsync keeps the index of a mailbox up to date with the mail
// server.
//
// A sweep lists the server's folders and asks each one for its STATUS. A
// folder whose status has changed since the last sweep is synced: its UIDs
// and flags are compared with the index, and the header fields of new
// messages are read. Every so often a sweep syncs every folder, since a
// change of flags other than \Seen does not show in a folder's status on a
// server without CONDSTORE.
//
// A message that another client moved from one folder to another leaves
// one and arrives in the other between two sweeps. Both folders' statuses
// change, both are synced in the same sweep, and the index recognises the
// message and keeps its id.
package mailsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/store"
)

// Defaults.
const (
	// defaultInterval is how often folders are checked for changes. A
	// check costs one STATUS command per folder.
	defaultInterval = time.Minute

	// defaultFullInterval is how often every folder is synced whatever its
	// status says.
	defaultFullInterval = 15 * time.Minute

	// defaultChunk is how many new messages are read and indexed at a
	// time, so that a first sync of a large folder does not hold it all in
	// memory.
	defaultChunk = 500

	// triggerDelay gathers requests for a sweep that come close together.
	triggerDelay = 150 * time.Millisecond
)

// Options configures a Syncer.
type Options struct {
	// Account labels log lines.
	Account string

	// Index is the account's part of the index, and Reader its mailbox.
	Index  *store.Account
	Reader *imapread.Reader

	// Logger receives progress and error messages, which carry folder names
	// and counts only. It defaults to slog.Default.
	Logger *slog.Logger
}

// Syncer keeps one account's index up to date.
type Syncer struct {
	idx *store.Account
	r   *imapread.Reader
	log *slog.Logger

	interval, fullInterval time.Duration
	chunk                  int
	trigger                chan struct{}

	mu       sync.Mutex // one sweep at a time
	last     map[string]imapread.Status
	lastFull time.Time

	dirtyMu sync.Mutex
	dirty   map[string]bool // folders to sync whatever their status says

	// betweenReads, in tests, runs after a folder has been read from the
	// server and before it is read from the index; beforeLast before the
	// last batch of a sync is written; and queued when ChangeFolders has
	// to wait for a sweep.
	betweenReads func(folder string)
	beforeLast   func()
	queued       func()
}

// New returns a Syncer. Nothing happens until Run or Sweep.
func New(opts Options) (*Syncer, error) {
	if opts.Index == nil || opts.Reader == nil {
		return nil, errors.New("mailsync: an index and a reader are needed")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Syncer{
		idx:          opts.Index,
		r:            opts.Reader,
		log:          logger.With("account", opts.Account),
		interval:     defaultInterval,
		fullInterval: defaultFullInterval,
		chunk:        defaultChunk,
		trigger:      make(chan struct{}, 1),
	}, nil
}

// Trigger asks for a sweep soon, as when the watcher has seen new mail. It
// never blocks.
func (s *Syncer) Trigger() {
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// TriggerFolder asks for a sweep soon that syncs the given folder whatever
// its status says, as when the watcher has seen a change of flags there,
// which a folder's status does not show. It never blocks.
func (s *Syncer) TriggerFolder(name string) {
	s.dirtyMu.Lock()
	if s.dirty == nil {
		s.dirty = make(map[string]bool)
	}
	s.dirty[name] = true
	s.dirtyMu.Unlock()
	s.Trigger()
}

// Run sweeps at once, then on a timer and whenever triggered, until ctx is
// cancelled.
func (s *Syncer) Run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.trigger:
			select {
			case <-ctx.Done():
				return
			case <-time.After(triggerDelay):
			}
		}
		s.mu.Lock()
		full := time.Since(s.lastFull) >= s.fullInterval
		s.mu.Unlock()
		if err := s.Sweep(ctx, full); err != nil && ctx.Err() == nil {
			s.log.Warn("the index could not be brought up to date", "error", err)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.interval)
	}
}

// Sweep brings the index up to date with the server. With full set, every
// folder is synced; otherwise only those whose status has changed.
func (s *Syncer) Sweep(ctx context.Context, full bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	started := time.Now()

	folders, err := s.r.Folders(ctx)
	if err != nil {
		return fmt.Errorf("listing folders: %w", err)
	}
	// Every IMAP server has an inbox. A list without one is a glitch, and
	// taking it at its word would empty the index.
	if !slices.ContainsFunc(folders, func(f imapread.Folder) bool { return f.Name == "INBOX" }) {
		return errors.New("the server listed no inbox; the folder list is not trusted")
	}
	infos := folderInfos(folders)
	boxes, err := s.idx.Mailboxes(ctx)
	if err != nil {
		return err
	}
	indexed := make(map[string]store.Mailbox, len(boxes))
	for _, b := range boxes {
		indexed[b.Name] = b
	}

	var names []string
	for _, f := range folders {
		if f.Selectable {
			names = append(names, f.Name)
		}
	}
	statuses, err := s.r.Statuses(ctx, names)
	if err != nil {
		return fmt.Errorf("asking about folders: %w", err)
	}

	// Folders asked for from now on go to the next sweep.
	s.dirtyMu.Lock()
	dirty := s.dirty
	s.dirty = nil
	s.dirtyMu.Unlock()

	var due []string
	for _, name := range names {
		st, ok := statuses[name]
		if !ok {
			continue // gone since it was listed
		}
		if _, known := indexed[name]; known && !full && !dirty[name] && s.last[name] == st {
			continue
		}
		due = append(due, name)
	}
	sw, done, err := s.bring(ctx, infos, due)
	if err != nil || !done {
		// What was asked for has not been done; it waits for the next try.
		s.dirtyMu.Lock()
		for name := range dirty {
			if s.dirty == nil {
				s.dirty = make(map[string]bool)
			}
			s.dirty[name] = true
		}
		s.dirtyMu.Unlock()
		return err
	}

	if s.last == nil {
		s.last = make(map[string]imapread.Status)
	}
	maps.DeleteFunc(s.last, func(name string, _ imapread.Status) bool { _, ok := statuses[name]; return !ok })
	for _, name := range sw.synced {
		s.last[name] = statuses[name]
	}
	if full {
		if s.lastFull.IsZero() {
			// The first full sweep is the one that builds the index, which
			// for a large mailbox takes a while; the operator wants to
			// know when it is done.
			_, counts, _, err := s.idx.MailboxCounts(ctx)
			if err == nil {
				total := 0
				for _, c := range counts {
					total += c.Emails
				}
				s.log.Info("index ready", "folders", len(folders), "messages", total,
					"took", time.Since(started).Round(time.Second).String())
			}
		}
		s.lastFull = started
	}
	if sw.added+sw.vanished+sw.changed > 0 || full {
		s.log.Debug("index brought up to date", "folders", len(sw.synced), "added", sw.added, "changed", sw.changed,
			"vanished", sw.vanished, "full", full, "took", time.Since(started).Round(time.Millisecond).String())
	}
	return nil
}

// SyncFolders brings the given folders up to date now, whatever their
// status says, and returns once the index has them, as after a message is
// added to one. It waits for a sweep under way to finish first.
//
// Folders new to the index are synced with them. The folder list is
// written whole, and a folder another client renamed is one of those that
// go and one of those that come: its messages are recognised as they
// arrive under the new name only if that is synced in the same batch.
func (s *Syncer) SyncFolders(ctx context.Context, names ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.syncFolders(ctx, names)
}

// ChangeFolders runs change, which changes folders on the server and then
// in the index, as a client's Mailbox/set does, in turn with sweeps and
// SyncFolders. It waits for a sweep under way to finish first.
//
// A sweep that listed the folders before such a change would write the
// list it read after it, and one that listed them between the change on
// the server and the one in the index would see a folder go and another
// come. Either way a renamed folder would lose its id and its messages
// theirs. change is given a function to use in place of SyncFolders,
// which would wait for change to end.
func (s *Syncer) ChangeFolders(ctx context.Context, change func(sync func(ctx context.Context, names ...string) error) error) error {
	if !s.mu.TryLock() {
		if s.queued != nil {
			s.queued()
		}
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	return change(func(ctx context.Context, names ...string) error { return s.syncFolders(ctx, names) })
}

// syncFolders is SyncFolders for a caller that holds mu.
func (s *Syncer) syncFolders(ctx context.Context, names []string) error {
	folders, err := s.r.Folders(ctx)
	if err != nil {
		return fmt.Errorf("listing folders: %w", err)
	}
	if !slices.ContainsFunc(folders, func(f imapread.Folder) bool { return f.Name == "INBOX" }) {
		return errors.New("the server listed no inbox; the folder list is not trusted")
	}
	boxes, err := s.idx.Mailboxes(ctx)
	if err != nil {
		return err
	}
	var due []string
	for _, f := range folders {
		if !f.Selectable {
			continue
		}
		if slices.Contains(names, f.Name) || !slices.ContainsFunc(boxes, func(b store.Mailbox) bool { return b.Name == f.Name }) {
			due = append(due, f.Name)
		}
	}
	_, _, err = s.bring(ctx, folderInfos(folders), due)
	return err
}

// planTries is how often a sync reads its folders again because a client
// changed a message meanwhile.
const planTries = 3

// bring syncs the named folders and writes the folder list.
//
// A client changes a message on the server first and then in the index,
// which it writes to at once and does not leave to the next sweep. If that
// falls between the sync's reading a folder from the server and its
// writing what it found, the index is ahead of what was read from the
// server, and the difference would be taken for a change on the server: a
// flag just set would be cleared again, and a message just moved would be
// destroyed, to come back under another id. The server would not be
// touched, and the next sweep would put the index right, but clients would
// have been told. So the last batch, which holds every departure and
// change of flags, is refused if a client's change was recorded after the
// sync began to read, and the folders are read again. Nothing else writes
// messages to the index meanwhile, since syncs take turns.
//
// It reports false if a client changed something on every try: the
// folders are then left for the next sweep, and asked for again.
func (s *Syncer) bring(ctx context.Context, infos []store.FolderInfo, names []string) (*sweep, bool, error) {
	for try := 1; ; try++ {
		mark := s.idx.Writes()
		boxes, err := s.idx.Mailboxes(ctx)
		if err != nil {
			return nil, false, err
		}
		indexed := make(map[string]store.Mailbox, len(boxes))
		for _, b := range boxes {
			indexed[b.Name] = b
		}
		sw := &sweep{s: s, ctx: ctx, infos: infos, indexed: indexed, mark: mark}
		for _, name := range names {
			if err := sw.plan(name); err != nil {
				return nil, false, err
			}
		}
		err = sw.run()
		if !errors.Is(err, store.ErrOverlap) {
			return sw, err == nil, err
		}
		if try == planTries {
			for _, name := range names {
				s.TriggerFolder(name)
			}
			return sw, false, nil
		}
	}
}

// sweep is the work of one Sweep.
type sweep struct {
	s       *Syncer
	ctx     context.Context
	infos   []store.FolderInfo
	indexed map[string]store.Mailbox
	mark    store.WriteMark // taken before anything was read

	plans  []*folderPlan
	synced []string

	added, changed, vanished int
}

// folderPlan is what one folder's sync found.
type folderPlan struct {
	name       string
	contents   *imapread.Contents
	renumbered bool // the index has the folder under another UIDVALIDITY
	sync       store.FolderSync
	newUIDs    []uint32
}

// plan compares one folder's content with the index.
func (sw *sweep) plan(name string) error {
	contents, err := sw.s.r.Contents(sw.ctx, name)
	if errors.Is(err, imapread.ErrNoFolder) {
		return nil // gone since it was listed; the next sweep sees that
	}
	if err != nil {
		return fmt.Errorf("reading a folder: %w", err)
	}
	if sw.s.betweenReads != nil {
		sw.s.betweenReads(name)
	}
	box, uids, err := sw.s.idx.Folder(sw.ctx, name)
	if err != nil {
		return err
	}
	p := &folderPlan{name: name, contents: contents}
	p.sync = store.FolderSync{Name: name, UIDValidity: contents.UIDValidity, ModSeq: contents.HighestModSeq}
	if contents.UIDNext > 0 {
		p.sync.SyncedUID = contents.UIDNext - 1
	}
	p.renumbered = box != nil && box.UIDValidity != 0 && box.UIDValidity != contents.UIDValidity
	if p.renumbered {
		sw.vanished += len(uids)
		uids = nil // everything the index has for the folder counts as gone
	}

	for uid, imapFlags := range contents.Flags {
		system, keywords, deleted := flags(imapFlags)
		have, known := uids[uid]
		switch {
		case deleted:
			// Left out of the index; if it was in, it goes.
		case !known:
			p.newUIDs = append(p.newUIDs, uid)
		case have.Flags != system || !slices.Equal(have.Keywords, keywords):
			p.sync.Changed = append(p.sync.Changed, store.FlagChange{UID: uid, Flags: system, Keywords: keywords})
		}
		p.sync.SyncedUID = max(p.sync.SyncedUID, uid)
	}
	for uid := range uids {
		if imapFlags, ok := contents.Flags[uid]; !ok {
			p.sync.Vanished = append(p.sync.Vanished, uid)
		} else if _, _, deleted := flags(imapFlags); deleted {
			p.sync.Vanished = append(p.sync.Vanished, uid)
		}
	}
	slices.Sort(p.newUIDs)
	slices.Sort(p.sync.Vanished)
	sw.plans = append(sw.plans, p)
	sw.synced = append(sw.synced, name)
	sw.changed += len(p.sync.Changed)
	sw.vanished += len(p.sync.Vanished)
	return nil
}

// run reads the new messages and writes everything to the index.
//
// Messages that may have moved from another folder have to reach the index
// in the same batch as the messages that left, or they would not be
// recognised. Those are the ones whose Message-ID is among the departed
// messages', and every message of a renumbered folder. They go in the last
// batch, together with every departure and flag change. Everything else is
// written as it is read, a chunk at a time.
func (sw *sweep) run() error {
	departed, err := sw.departedIDs()
	if err != nil {
		return err
	}

	// Until the last batch, the folder list keeps folders the server no
	// longer has, so that messages in them wait to be recognised elsewhere.
	interim := slices.Clone(sw.infos)
	for name, box := range sw.indexed {
		if !slices.ContainsFunc(sw.infos, func(f store.FolderInfo) bool { return f.Name == name }) {
			interim = append(interim, store.FolderInfo{Name: name, Delimiter: box.Delimiter, Role: box.Role, Subscribed: box.Subscribed, Selectable: box.Selectable})
		}
	}
	listed := false

	for _, p := range sw.plans {
		for start := 0; start < len(p.newUIDs); start += sw.s.chunk {
			uids := p.newUIDs[start:min(start+sw.s.chunk, len(p.newUIDs))]
			headers, err := sw.s.r.Headers(sw.ctx, p.name, p.contents.UIDValidity, uids, IndexedFields)
			if err != nil {
				return fmt.Errorf("reading new messages: %w", err)
			}
			var now []store.NewEmail
			for _, h := range headers {
				e, ok := newEmail(h)
				if !ok {
					continue
				}
				sw.added++
				if p.renumbered || departed[e.MessageID] {
					p.sync.Added = append(p.sync.Added, e)
				} else {
					now = append(now, e)
				}
			}
			if len(now) == 0 {
				continue
			}
			b := &store.Batch{Syncs: []store.FolderSync{{Name: p.name, UIDValidity: p.contents.UIDValidity, SyncedUID: sw.syncedSoFar(p), Added: now}}}
			if !listed {
				b.Folders, listed = interim, true
			}
			if err := sw.s.idx.Apply(sw.ctx, b); err != nil {
				return err
			}
		}
	}

	final := &store.Batch{Folders: sw.infos, Writes: sw.mark}
	for _, p := range sw.plans {
		final.Syncs = append(final.Syncs, p.sync)
	}
	if sw.s.beforeLast != nil {
		sw.s.beforeLast()
	}
	return sw.s.idx.Apply(sw.ctx, final)
}

// syncedSoFar is the SyncedUID to record for a folder while its new
// messages are still being read: what the index had, so that nothing is
// taken as done before it is.
func (sw *sweep) syncedSoFar(p *folderPlan) uint32 {
	if box, ok := sw.indexed[p.name]; ok && !p.renumbered {
		return box.SyncedUID
	}
	return 0
}

// departedIDs returns the Message-IDs of the messages leaving the index in
// this sweep.
func (sw *sweep) departedIDs() (map[string]bool, error) {
	var ids []string
	for _, p := range sw.plans {
		box, uids, err := sw.s.idx.Folder(sw.ctx, p.name)
		if err != nil {
			return nil, err
		}
		if box == nil {
			continue
		}
		if p.renumbered {
			for _, e := range uids {
				ids = append(ids, e.ID)
			}
			continue
		}
		for _, uid := range p.sync.Vanished {
			if e, ok := uids[uid]; ok {
				ids = append(ids, e.ID)
			}
		}
	}
	// Folders that are gone take their messages with them.
	for name := range sw.indexed {
		if slices.ContainsFunc(sw.infos, func(f store.FolderInfo) bool { return f.Name == name }) {
			continue
		}
		_, uids, err := sw.s.idx.Folder(sw.ctx, name)
		if err != nil {
			return nil, err
		}
		for _, e := range uids {
			ids = append(ids, e.ID)
		}
	}
	departed := make(map[string]bool)
	for start := 0; start < len(ids); start += sw.s.chunk {
		list, _, err := sw.s.idx.Emails(sw.ctx, ids[start:min(start+sw.s.chunk, len(ids))])
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if id := ownID(fields(e.Header)); id != "" {
				departed[id] = true
			}
		}
	}
	return departed, nil
}

// newEmail turns what the server said about a message into an entry for the
// index. It reports false for a message flagged \Deleted.
func newEmail(h imapread.Header) (store.NewEmail, bool) {
	system, keywords, deleted := flags(h.Flags)
	if deleted || h.UID == 0 {
		return store.NewEmail{}, false
	}
	f := fields(h.Fields)
	received := h.Received
	if received.IsZero() {
		received = time.Now()
	}
	return store.NewEmail{
		UID:        h.UID,
		Received:   received.UTC(),
		Sent:       sentAt(f),
		Size:       h.Size,
		Flags:      system,
		Keywords:   keywords,
		MessageID:  ownID(f),
		References: references(f),
		Header:     h.Fields,
	}, true
}
