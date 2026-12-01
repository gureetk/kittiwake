package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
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
