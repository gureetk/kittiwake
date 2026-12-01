package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// queryFixture indexes five messages in two folders and returns their ids
// by UID, with the mailbox ids by name.
//
//	uid  folder   received  size  sent            flags    keywords  thread
//	1    INBOX    t0+1m     1001  t0+5h           seen               A
//	2    INBOX    t0+2m     1002  -               flagged  work      B
//	3    INBOX    t0+3m     1003  t0-1h                              A (replies to 1)
//	4    Archive  t0+4m     1004  t0+4m           seen     work      C
//	5    Archive  t0+5m     5000  t0+5m                              A (replies to 3)
func queryFixture(t *testing.T) (*Account, map[uint32]string, map[string]string) {
	_, a := open(t)
	m1, m2, m3, m4, m5 := newEmail(1, "<1@x>"), newEmail(2, "<2@x>"), newEmail(3, "<3@x>"), newEmail(4, "<4@x>"), newEmail(5, "<5@x>")
	m1.Flags, m1.Sent = FlagSeen, t0.Add(5*time.Hour)
	m2.Flags, m2.Keywords = FlagFlagged, []string{"work"}
	m3.Sent, m3.References = t0.Add(-time.Hour), []string{"<1@x>"}
	m4.Flags, m4.Keywords, m4.Sent = FlagSeen, []string{"work"}, m4.Received
	m5.Size, m5.Sent, m5.References = 5000, m5.Received, []string{"<1@x>", "<3@x>"}
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs: []FolderSync{
			{Name: "INBOX", UIDValidity: 1, SyncedUID: 3, Added: []NewEmail{m1, m2, m3}},
			{Name: "Archive", UIDValidity: 1, SyncedUID: 5, Added: []NewEmail{m4, m5}},
		},
	})
	ids := make(map[uint32]string)
	for uid, e := range byUID(t, a, "INBOX") {
		ids[uid] = e.ID
	}
	for uid, e := range byUID(t, a, "Archive") {
		ids[uid] = e.ID
	}
	return a, ids, mailboxIDs(t, a)
}

func TestQuery(t *testing.T) {
	a, id, box := queryFixture(t)
	size := func(n int64) *int64 { return &n }
	ids := func(uids ...uint32) []string {
		out := make([]string, len(uids))
		for i, uid := range uids {
			out[i] = id[uid]
		}
		return out
	}
	tests := []struct {
		name string
		q    Query
		want []string
	}{
		{"everything, newest first", Query{}, ids(5, 4, 3, 2, 1)},
		{"in a mailbox", Query{Filter: Condition{InMailbox: box["INBOX"]}}, ids(3, 2, 1)},
		{"in an unknown mailbox", Query{Filter: Condition{InMailbox: "m-none"}}, ids()},
		{"elsewhere", Query{Filter: Condition{InMailboxOtherThan: []string{box["INBOX"]}}}, ids(5, 4)},
		{"received before", Query{Filter: Condition{Before: t0.Add(3 * time.Minute)}}, ids(2, 1)},
		{"received after", Query{Filter: Condition{After: t0.Add(3 * time.Minute)}}, ids(5, 4, 3)},
		{"size", Query{Filter: Condition{MinSize: size(1002), MaxSize: size(1004)}}, ids(3, 2)},
		{"seen", Query{Filter: Condition{HasKeyword: "$seen"}}, ids(4, 1)},
		{"not seen", Query{Filter: Condition{NotKeyword: "$Seen"}}, ids(5, 3, 2)},
		{"keyword", Query{Filter: Condition{HasKeyword: "WORK"}}, ids(4, 2)},
		{"keyword that is a prefix", Query{Filter: Condition{HasKeyword: "wor"}}, ids()},
		{"two conditions in one", Query{Filter: Condition{InMailbox: box["INBOX"], NotKeyword: "$seen"}}, ids(3, 2)},
		{"or", Query{Filter: Operator{Op: "OR", Conditions: []Filter{
			Condition{HasKeyword: "$flagged"}, Condition{InMailbox: box["Archive"]},
		}}}, ids(5, 4, 2)},
		{"not", Query{Filter: Operator{Op: "NOT", Conditions: []Filter{
			Condition{HasKeyword: "work"}, Condition{HasKeyword: "$seen"},
		}}}, ids(5, 3)},
		{"and with ids", Query{Filter: Operator{Op: "AND", Conditions: []Filter{
			IDSet(ids(1, 2, 4)), Condition{InMailbox: box["INBOX"]},
		}}}, ids(2, 1)},
		{"no ids", Query{Filter: IDSet{}}, ids()},
		{"empty or", Query{Filter: Operator{Op: "OR"}}, ids()},
		{"empty and", Query{Filter: &Operator{Op: "AND"}}, ids(5, 4, 3, 2, 1)},
		{"oldest first", Query{Sort: []Sort{{Property: "receivedAt", Ascending: true}}}, ids(1, 2, 3, 4, 5)},
		{"by size", Query{Sort: []Sort{{Property: "size"}}}, ids(5, 4, 3, 2, 1)},
		{"by date sent, unknown as received", Query{Sort: []Sort{{Property: "sentAt", Ascending: true}}}, ids(3, 2, 4, 5, 1)},
		{"by keyword then date", Query{Filter: Condition{InMailbox: box["INBOX"]}, Sort: []Sort{{Property: "size", Ascending: true}}}, ids(1, 2, 3)},
		{"some in thread seen", Query{Filter: Condition{SomeInThreadHaveKeyword: "$seen"}}, ids(5, 4, 3, 1)},
		{"none in thread seen", Query{Filter: Condition{NoneInThreadHaveKeyword: "$seen"}}, ids(2)},
		{"all in thread seen", Query{Filter: Condition{AllInThreadHaveKeyword: "$seen"}}, ids(4)},
		{"all in thread with a keyword", Query{Filter: Condition{AllInThreadHaveKeyword: "work"}}, ids(4, 2)},
		{"threads collapsed", Query{CollapseThreads: true}, ids(5, 4, 2)},
		{"threads collapsed, oldest first", Query{CollapseThreads: true, Sort: []Sort{{Property: "receivedAt", Ascending: true}}}, ids(1, 2, 4)},
		{"threads collapsed in a mailbox", Query{CollapseThreads: true, Filter: Condition{InMailbox: box["INBOX"]}}, ids(3, 2)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, state, err := a.Query(context.Background(), tt.q)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
			if state == "" {
				t.Error("no state")
			}
		})
	}
}

func TestQueryRefuses(t *testing.T) {
	a, _, _ := queryFixture(t)
	if _, _, err := a.Query(context.Background(), Query{Sort: []Sort{{Property: "subject"}}}); !errors.Is(err, ErrUnsupportedSort) {
		t.Errorf("sort by subject: %v", err)
	}
	if _, _, err := a.Query(context.Background(), Query{Filter: Operator{Op: "XOR"}}); !errors.Is(err, ErrUnsupportedFilter) {
		t.Errorf("unknown operator: %v", err)
	}
	if _, _, err := a.Query(context.Background(), Query{Filter: nil}); err != nil {
		t.Errorf("no filter: %v", err)
	}
}

// A message's values, which reach the query as parameters, cannot change
// what the query does.
func TestQueryValuesAreParameters(t *testing.T) {
	a, _, box := queryFixture(t)
	for _, evil := range []string{"' OR 1=1 --", "x') OR ('1'='1", `"); DROP TABLE emails; --`} {
		got, _, err := a.Query(context.Background(), Query{Filter: Condition{InMailbox: evil, HasKeyword: evil}})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("%q matched %d messages", evil, len(got))
		}
	}
	if got, _, _ := a.Query(context.Background(), Query{Filter: Condition{InMailbox: box["INBOX"]}}); len(got) != 3 {
		t.Fatal("the index was damaged")
	}
}

// The state of a query moves with messages and with threads, whichever
// changed last.
func TestQueryStateFollowsMessagesAndThreads(t *testing.T) {
	_, a := open(t)
	ctx := context.Background()
	queryState := func() string {
		t.Helper()
		_, state, err := a.Query(ctx, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	apply(t, a, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@x>")}}},
	})
	// A new message's thread is recorded after the message.
	if got, email, thread := queryState(), state(t, a, TypeEmail), state(t, a, TypeThread); got != thread || got == email {
		t.Errorf("after a message arrived: query state %s, messages %s, threads %s", got, email, thread)
	}
	// A change of flags is a change to the message alone.
	record(t, a, &Written{Flags: []WrittenFlags{{ID: byUID(t, a, "INBOX")[1].ID, Flags: FlagSeen}}})
	if got, email, thread := queryState(), state(t, a, TypeEmail), state(t, a, TypeThread); got != email || got == thread {
		t.Errorf("after a message was read: query state %s, messages %s, threads %s", got, email, thread)
	}
}

// windowFixture indexes a few hundred messages in three folders, in
// threads that cross folders, with many of them received at the same
// minute, of the same size, or sent at the same hour, so that the order
// among equals is put to the test.
func windowFixture(t *testing.T) (*Account, []string, map[string]string) {
	_, a := open(t)
	const n = 300
	folders := []string{"INBOX", "Archive", "Lists"}
	added := make(map[string][]NewEmail)
	for i := range n {
		e := newEmail(uint32(i+1), fmt.Sprintf("<%d@example.org>", i))
		e.Received = t0.Add(time.Duration(i%40) * time.Minute)
		e.Size = 1000 + int64(i%7)
		if i%5 != 0 {
			e.Sent = t0.Add(time.Duration(i%13) * time.Hour)
		}
		e.Flags = Flags(i % 4)
		if i%3 == 0 {
			e.Keywords = []string{"work"}
		}
		// Threads of one to six messages.
		if root := i - i%(1+i%6); root != i {
			e.References = []string{fmt.Sprintf("<%d@example.org>", root)}
		}
		folder := folders[i*7%len(folders)]
		e.UID = uint32(len(added[folder]) + 1)
		added[folder] = append(added[folder], e)
	}
	list := inbox()
	list = append(list, FolderInfo{Name: "Lists", Delimiter: "/", Selectable: true})
	b := &Batch{Folders: list}
	for _, folder := range folders {
		b.Syncs = append(b.Syncs, FolderSync{Name: folder, UIDValidity: 1, SyncedUID: uint32(len(added[folder])), Added: added[folder]})
	}
	apply(t, a, b)
	all, _, err := a.Query(context.Background(), Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != n {
		t.Fatalf("%d messages indexed, want %d", len(all), n)
	}
	return a, all, mailboxIDs(t, a)
}

// A window of a query is exactly that stretch of the whole list, whatever
// the filter, the order, the stretch and whether threads are collapsed.
func TestQueryWindowIsAStretchOfTheList(t *testing.T) {
	a, all, box := windowFixture(t)
	ctx := context.Background()
	size := func(n int64) *int64 { return &n }
	var some IDSet
	for i, id := range all {
		if i%3 != 1 {
			some = append(some, id)
		}
	}
	// The first few filters are tried with every order, the others with
	// a few, which keeps the test quick enough to run often.
	filters := []struct {
		name string
		f    Filter
	}{
		{"everything", nil},
		{"inbox", Condition{InMailbox: box["INBOX"]}},
		{"some in thread", Condition{SomeInThreadHaveKeyword: "work"}},
		{"ids", Operator{Op: "AND", Conditions: []Filter{some, Condition{InMailboxOtherThan: []string{box["Lists"]}}}}},
		{"archive", Condition{InMailbox: box["Archive"]}},
		{"elsewhere", Condition{InMailboxOtherThan: []string{box["INBOX"]}}},
		{"seen", Condition{HasKeyword: "$seen"}},
		{"not work", Condition{NotKeyword: "work"}},
		{"sizes and times", Condition{MinSize: size(1002), MaxSize: size(1006), After: t0.Add(5 * time.Minute), Before: t0.Add(30 * time.Minute)}},
		{"none in thread", Condition{NoneInThreadHaveKeyword: "$flagged"}},
		{"all in thread", Condition{AllInThreadHaveKeyword: "$seen"}},
		{"and", Operator{Op: "AND", Conditions: []Filter{Condition{InMailbox: box["INBOX"]}, Condition{NotKeyword: "$seen"}}}},
		{"or", Operator{Op: "OR", Conditions: []Filter{Condition{HasKeyword: "work"}, Condition{InMailbox: box["Archive"]}}}},
		{"not", Operator{Op: "NOT", Conditions: []Filter{Condition{InMailbox: box["INBOX"]}}}},
		{"no ids", IDSet{}},
	}
	sorts := [][]Sort{
		nil,
		{{Property: "receivedAt", Ascending: true}},
		{{Property: "receivedAt"}},
		{{Property: "sentAt", Ascending: true}},
		{{Property: "sentAt"}},
		{{Property: "size", Ascending: true}},
		{{Property: "size"}},
		{{Property: "size", Ascending: true}, {Property: "receivedAt"}},
		{{Property: "sentAt"}, {Property: "size", Ascending: true}},
	}
	for i, f := range filters {
		for j, s := range sorts {
			if i >= 4 && j != 0 && j != 5 && j < 7 {
				continue
			}
			for _, collapse := range []bool{false, true} {
				q := Query{Filter: f.f, Sort: s, CollapseThreads: collapse}
				full, state, err := a.Query(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				n := len(full)
				for k, position := range []int{0, 1, 7, n - 1, n, math.MaxInt} {
					if position < 0 {
						continue
					}
					for l, limit := range []int{0, 1, 4, math.MaxInt} {
						// With and without the total in turn, so that each
						// position and each limit meets both.
						total := (k+l)%2 == 0
						what := fmt.Sprintf("%s, sorted %v, collapsed %v, from %d for %d, total %v", f.name, s, collapse, position, limit, total)
						w, got, err := a.QueryWindow(ctx, q, position, limit, total)
						if err != nil {
							t.Fatalf("%s: %v", what, err)
						}
						start := min(position, n)
						want := full[start : start+min(n-start, limit)]
						wantTotal := -1
						if total {
							wantTotal = n
						}
						if w.Position != start || !slices.Equal(w.IDs, want) || w.IDs == nil || w.Total != wantTotal {
							t.Fatalf("%s: from %d %v total %d; want from %d %v total %d", what, w.Position, w.IDs, w.Total, start, want, wantTotal)
						}
						if got != state {
							t.Fatalf("%s: state %s, want %s", what, got, state)
						}
					}
				}
			}
		}
	}

	// The fixture has the equals it is meant to have, among them some
	// that differ in nothing a query sorts by.
	sizes, times := make(map[int64]int), make(map[int64]int)
	for _, e := range emails(t, a, all...) {
		sizes[e.Size]++
		times[e.Received.Unix()*10000+e.Size]++
	}
	if len(sizes) > 10 || len(times) == len(all) {
		t.Fatalf("too few equals: %d sizes, %d received times and sizes for %d messages", len(sizes), len(times), len(all))
	}
	threads, _, err := a.Query(ctx, Query{CollapseThreads: true})
	if err != nil || len(threads) > len(all)/2 {
		t.Fatalf("%d threads for %d messages, %v", len(threads), len(all), err)
	}
}

func TestQueryWindowRefusesANegativeStretch(t *testing.T) {
	a, _, _ := queryFixture(t)
	for _, w := range [][2]int{{-1, 1}, {0, -1}, {math.MinInt, 0}} {
		if _, _, err := a.QueryWindow(context.Background(), Query{}, w[0], w[1], false); err == nil {
			t.Errorf("a window from %d for %d", w[0], w[1])
		}
	}
	if _, _, err := a.QueryWindow(context.Background(), Query{Sort: []Sort{{Property: "subject"}}}, 0, 1, false); !errors.Is(err, ErrUnsupportedSort) {
		t.Errorf("sort by subject: %v", err)
	}
}

// A window counts the results only when asked for their number, or when
// it cannot tell otherwise whether they reach as far as it starts. SQLite
// reports each statement as it starts.
func TestQueryWindowCountsOnlyWhenItMust(t *testing.T) {
	a, _, box := queryFixture(t)
	ctx := context.Background()
	var counts int
	traceReads(t, a.st, sqlite3.TRACE_STMT, func(_ *sqlite3.Stmt, sql string) {
		if strings.Contains(sql, "count(") {
			counts++
		}
	})
	inbox := Condition{InMailbox: box["INBOX"]}
	for _, tt := range []struct {
		name            string
		q               Query
		position, limit int
		total, counts   bool
	}{
		{"a page", Query{Filter: inbox}, 0, 2, false, false},
		{"a later page", Query{Filter: inbox}, 1, 1, false, false},
		{"nothing to show", Query{Filter: IDSet{}}, 0, 2, false, false},
		{"a page of threads", Query{CollapseThreads: true}, 0, 2, false, false},
		{"no room among threads", Query{CollapseThreads: true}, 1, 0, false, false},
		{"past the end of the threads", Query{CollapseThreads: true}, 9, 1, false, false},
		{"every thread, with the total", Query{CollapseThreads: true}, 0, 9, true, false},
		{"with the total", Query{Filter: inbox}, 0, 2, true, true},
		{"threads with the total", Query{CollapseThreads: true}, 0, 1, true, true},
		{"past the end", Query{Filter: inbox}, 9, 1, false, true},
		{"no room", Query{Filter: inbox}, 1, 0, false, true},
	} {
		counts = 0
		if _, _, err := a.QueryWindow(ctx, tt.q, tt.position, tt.limit, tt.total); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if tt.counts && counts != 1 || !tt.counts && counts != 0 {
			t.Errorf("%s: counted %d times", tt.name, counts)
		}
	}
}
