package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

// A client that follows the change log in pages of random size always ends
// up knowing exactly the messages and threads that exist, and is never told
// of a change to something it has not heard of. Every mailbox whose counts
// a sync changed is among the mailboxes changed.
func TestChangesFollowedByAClient(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { followChanges(t, seed) })
	}
}

func followChanges(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 1))
	st, a := open(t)
	st.tombstones = 1000
	ctx := context.Background()
	apply(t, a, &Batch{Folders: append(inbox(), FolderInfo{Name: "Lists", Delimiter: "/", Selectable: true})})

	type client struct {
		state string
		known map[string]bool
	}
	emailsClient := client{state: state(t, a, TypeEmail), known: map[string]bool{}}
	threadsClient := client{state: state(t, a, TypeThread), known: map[string]bool{}}
	follow := func(c *client, typ Type) {
		for pages := 0; ; pages++ {
			if pages > 1000 {
				t.Fatal("paging does not end")
			}
			ch, err := a.Changes(ctx, typ, c.state, 1+rng.IntN(4))
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ch.Created {
				if c.known[id] {
					t.Fatalf("type %d: %s created twice", typ, id)
				}
				c.known[id] = true
			}
			for _, id := range ch.Updated {
				if !c.known[id] {
					t.Fatalf("type %d: %s updated before it was created", typ, id)
				}
			}
			for _, id := range ch.Destroyed {
				delete(c.known, id)
			}
			c.state = ch.NewState
			if !ch.HasMore {
				return
			}
		}
	}

	// The server's folders, as UID to Message-ID, and the next UID of each.
	folders := map[string]map[uint32]string{"INBOX": {}, "Archive": {}, "Lists": {}}
	next := map[string]uint32{"INBOX": 1, "Archive": 1, "Lists": 1}
	conversation := 0
	add := func(folder, msgid string, refs []string) NewEmail {
		uid := next[folder]
		next[folder]++
		folders[folder][uid] = msgid
		e := newEmail(uid, msgid)
		e.Size = int64(len(msgid))
		e.References = refs
		e.Flags = Flags(rng.IntN(16))
		return e
	}
	pick := func(folder string) (uint32, bool) {
		var uids []uint32
		for uid := range folders[folder] {
			uids = append(uids, uid)
		}
		if len(uids) == 0 {
			return 0, false
		}
		slices.Sort(uids)
		return uids[rng.IntN(len(uids))], true
	}

	for round := range 60 {
		var syncs []FolderSync
		for _, folder := range []string{"INBOX", "Archive", "Lists"} {
			s := FolderSync{Name: folder, UIDValidity: 1}
			for range rng.IntN(3) {
				switch rng.IntN(4) {
				case 0, 1: // new mail, sometimes a reply
					conversation++
					var refs []string
					if conversation > 1 && rng.IntN(2) == 0 {
						refs = []string{fmt.Sprintf("<%d@x>", rng.IntN(conversation-1)+1)}
					}
					s.Added = append(s.Added, add(folder, fmt.Sprintf("<%d@x>", conversation), refs))
				case 2: // read
					if uid, ok := pick(folder); ok {
						s.Changed = append(s.Changed, FlagChange{UID: uid, Flags: Flags(rng.IntN(16))})
					}
				case 3: // deleted
					if uid, ok := pick(folder); ok && !slices.Contains(s.Vanished, uid) {
						s.Vanished = append(s.Vanished, uid)
						delete(folders[folder], uid)
					}
				}
			}
			syncs = append(syncs, s)
		}
		// Now and then a move from the inbox to the archive.
		if uid, ok := pick("INBOX"); ok && rng.IntN(3) == 0 && !slices.Contains(syncs[0].Vanished, uid) {
			msgid := folders["INBOX"][uid]
			delete(folders["INBOX"], uid)
			syncs[0].Vanished = append(syncs[0].Vanished, uid)
			syncs[0].Changed = slices.DeleteFunc(syncs[0].Changed, func(c FlagChange) bool { return c.UID == uid })
			syncs[1].Added = append(syncs[1].Added, add("Archive", msgid, nil))
		}
		for i := range syncs {
			syncs[i].SyncedUID = next[syncs[i].Name] - 1
		}
		_, countsBefore, _, err := a.MailboxCounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		boxState := state(t, a, TypeMailbox)
		apply(t, a, &Batch{Syncs: syncs})
		_, countsAfter, _, err := a.MailboxCounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		told := changes(t, a, TypeMailbox, boxState).Updated
		for _, id := range slices.Concat(slices.Collect(maps.Keys(countsBefore)), slices.Collect(maps.Keys(countsAfter))) {
			if countsBefore[id] != countsAfter[id] && !slices.Contains(told, id) {
				t.Fatalf("round %d: the counts of mailbox %s went from %+v to %+v, and it is not among the changed %v",
					round, id, countsBefore[id], countsAfter[id], told)
			}
		}

		if round%3 == 0 || round == 59 {
			follow(&emailsClient, TypeEmail)
			follow(&threadsClient, TypeThread)

			ids, _, err := a.Query(ctx, Query{})
			if err != nil {
				t.Fatal(err)
			}
			known := make([]string, 0, len(emailsClient.known))
			for id := range emailsClient.known {
				known = append(known, id)
			}
			if !sameSet(known, ids) {
				t.Fatalf("round %d: the client knows %d messages, the index has %d", round, len(known), len(ids))
			}
			threads := make(map[string]bool)
			for _, e := range emails(t, a, ids...) {
				threads[e.ThreadID] = true
			}
			if len(threads) != len(threadsClient.known) {
				t.Fatalf("round %d: the client knows %d threads, the index has %d", round, len(threadsClient.known), len(threads))
			}
			for id := range threads {
				if !threadsClient.known[id] {
					t.Fatalf("round %d: the client does not know thread %s", round, id)
				}
			}
		}
	}
}

// Reading the log in two halves gives what sorting the whole of it gave,
// to the id and the order: the same lists, the same new state and the
// same word on whether there is more, from every state and for every size
// of page, over logs that create, update and destroy objects of two types
// and forget the oldest destroyed ones.
func TestChangesReadInHalvesAsWhenSorted(t *testing.T) {
	for seed := range uint64(16) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { compareChanges(t, seed) })
	}
}

func compareChanges(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 2))
	st, a := open(t)
	st.tombstones = 1 + rng.IntN(6)
	ctx := context.Background()
	types := []Type{TypeEmail, TypeIdentity}
	live := map[Type][]string{}
	made := 0

	write := func() {
		t.Helper()
		err := st.write(ctx, func(tx *sql.Tx) error {
			w, err := a.begin(ctx, tx)
			if err != nil {
				return err
			}
			for range 1 + rng.IntN(6) {
				typ := types[rng.IntN(len(types))]
				ids := live[typ]
				switch n := rng.IntN(10); {
				case n < 4 || len(ids) == 0:
					made++
					id := fmt.Sprintf("x%d", made)
					live[typ] = append(ids, id)
					err = w.record(typ, id, created)
				case n < 7:
					err = w.record(typ, ids[rng.IntN(len(ids))], updated)
				default:
					i := rng.IntN(len(ids))
					err = w.record(typ, ids[i], destroyed)
					live[typ] = slices.Delete(ids, i, i+1)
				}
				if err != nil {
					return err
				}
			}
			return w.finish()
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	compare := func() {
		t.Helper()
		var seq int64
		if err := st.db.QueryRow("SELECT seq FROM accounts WHERE account = ?", a.key).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		for _, typ := range types {
			for from := int64(0); from <= seq+1; from++ {
				since := st.state(from)
				for _, max := range []int{1, 2, 4, 0} {
					got, gotErr := a.Changes(ctx, typ, since, max)
					want, wantErr := changesBySorting(ctx, a, typ, since, max)
					if gotErr != nil || wantErr != nil {
						if !errors.Is(gotErr, wantErr) && gotErr != wantErr {
							t.Fatalf("type %d from %d, max %d: error %v, want %v", typ, from, max, gotErr, wantErr)
						}
						continue
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("type %d from %d, max %d:\n got %+v\nwant %+v", typ, from, max, got, want)
					}
				}
			}
		}
	}
	for round := range 24 {
		write()
		if round%12 == 11 {
			compare()
		}
	}
}

// changesBySorting is Changes as it was written first, sorting every change
// since the state by where it is heard of. It is kept as the reference the
// faster reading is held to.
func changesBySorting(ctx context.Context, a *Account, t Type, since string, max int) (*Changes, error) {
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
		rows, err := tx.QueryContext(ctx,
			`SELECT id, created, changed, destroyed, CASE WHEN created > ?1 THEN created ELSE changed END AS heard
			 FROM changes WHERE account = ?2 AND type = ?3 AND changed > ?1 ORDER BY heard`,
			from, a.key, t)
		if err != nil {
			return err
		}
		defer rows.Close()
		reached, latest, count := from, from, 0
		for rows.Next() {
			var (
				id                      string
				created, changed, heard int64
				destroyed               bool
			)
			if err := rows.Scan(&id, &created, &changed, &destroyed, &heard); err != nil {
				return err
			}
			if count == max {
				out.HasMore = true
				break
			}
			reached, latest = heard, max64(latest, changed)
			switch {
			case created > from && destroyed:
				continue
			case created > from:
				out.Created = append(out.Created, id)
			case destroyed:
				out.Destroyed = append(out.Destroyed, id)
			default:
				out.Updated = append(out.Updated, id)
			}
			count++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if out.HasMore {
			out.NewState = a.st.state(reached)
		} else {
			out.NewState = a.st.state(latest)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
