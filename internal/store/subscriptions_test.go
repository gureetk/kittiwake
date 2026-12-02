package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestSubscriptions(t *testing.T) {
	ctx := context.Background()
	_, a := open(t)
	for _, name := range []string{"phone", "tablet"} {
		if _, err := a.AddDevice(ctx, name); err != nil {
			t.Fatal(err)
		}
	}

	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	first := Subscription{
		Device:   "phone",
		ClientID: "client-1",
		URL:      "https://push.example.org/one",
		Keys:     &PushKeys{P256DH: "BKey", Auth: "secret"},
		Code:     "code-1",
		Expires:  expires,
		Types:    []string{"Email"},
		Created:  time.Unix(1000, 0),
	}
	id1, err := a.AddSubscription(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := a.AddSubscription(ctx, Subscription{Device: "phone", ClientID: "client-2", URL: "https://push.example.org/two", Code: "code-2", Created: time.Unix(2000, 0)})
	if err != nil {
		t.Fatal(err)
	}
	id3, err := a.AddSubscription(ctx, Subscription{Device: "tablet", ClientID: "client-3", URL: "https://push.example.org/three", Code: "code-3", Types: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if id1 == id2 || id1 == "" || id1[0] != 'p' {
		t.Fatalf("ids %q and %q", id1, id2)
	}

	phone, err := a.Subscriptions(ctx, "phone")
	if err != nil {
		t.Fatal(err)
	}
	if len(phone) != 2 || phone[0].ID != id1 || phone[1].ID != id2 {
		t.Fatalf("the phone's subscriptions: %+v", phone)
	}
	got := phone[0]
	if got.ClientID != "client-1" || got.URL != first.URL || got.Code != "code-1" || got.Verified ||
		*got.Keys != *first.Keys || !got.Expires.Equal(expires) || !slices.Equal(got.Types, []string{"Email"}) ||
		!got.Created.Equal(first.Created) || got.Device != "phone" {
		t.Errorf("read back as %+v", got)
	}
	if phone[1].Keys != nil || !phone[1].Expires.IsZero() || phone[1].Types != nil {
		t.Errorf("a subscription without keys, expiry or types read back as %+v", phone[1])
	}

	all, err := a.Subscriptions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[2].ID != id3 || all[2].Types == nil || len(all[2].Types) != 0 {
		t.Errorf("all subscriptions: %+v", all)
	}

	got.Verified = true
	got.Expires = time.Time{}
	got.Types = nil
	got.URL = "https://push.example.org/changed" // not saved: it never changes
	if err := a.UpdateSubscription(ctx, got); err != nil {
		t.Fatal(err)
	}
	phone, _ = a.Subscriptions(ctx, "phone")
	if !phone[0].Verified || !phone[0].Expires.IsZero() || phone[0].Types != nil || phone[0].URL != first.URL {
		t.Errorf("after the update: %+v", phone[0])
	}

	// A device cannot change or remove another's.
	other := phone[0]
	other.Device = "tablet"
	if err := a.UpdateSubscription(ctx, other); !errors.Is(err, ErrNoSubscription) {
		t.Errorf("updating another device's subscription: %v", err)
	}
	if err := a.RemoveSubscription(ctx, "tablet", id1); !errors.Is(err, ErrNoSubscription) {
		t.Errorf("removing another device's subscription: %v", err)
	}
	if err := a.RemoveSubscription(ctx, "phone", id1); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveSubscription(ctx, "phone", id1); !errors.Is(err, ErrNoSubscription) {
		t.Errorf("removing it twice: %v", err)
	}
	// Any device's, for the server itself.
	if err := a.RemoveSubscription(ctx, "", id2); err != nil {
		t.Fatal(err)
	}

	// Removing a device takes its subscriptions with it.
	if err := a.RemoveDevice(ctx, "tablet"); err != nil {
		t.Fatal(err)
	}
	if all, _ := a.Subscriptions(ctx, ""); len(all) != 0 {
		t.Errorf("left after removing everything: %+v", all)
	}
}

func TestSubscriptionLimit(t *testing.T) {
	ctx := context.Background()
	_, a := open(t)
	for _, name := range []string{"phone", "tablet"} {
		if _, err := a.AddDevice(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	for range MaxSubscriptions {
		if _, err := a.AddSubscription(ctx, Subscription{Device: "phone", URL: "https://push.example.org/x", Code: "c"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.AddSubscription(ctx, Subscription{Device: "phone", URL: "https://push.example.org/x", Code: "c"}); !errors.Is(err, ErrTooManySubscriptions) {
		t.Errorf("one too many: %v", err)
	}
	if _, err := a.AddSubscription(ctx, Subscription{Device: "tablet", URL: "https://push.example.org/x", Code: "c"}); err != nil {
		t.Errorf("another device's first: %v", err)
	}
}

func TestPruneSubscriptions(t *testing.T) {
	ctx := context.Background()
	_, a := open(t)
	if _, err := a.AddDevice(ctx, "phone"); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_000_000, 0)
	add := func(verified bool, created time.Time, expires time.Time) string {
		id, err := a.AddSubscription(ctx, Subscription{Device: "phone", URL: "https://push.example.org/x", Code: "c",
			Verified: verified, Created: created, Expires: expires})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	keep := []string{
		add(true, now.Add(-48*time.Hour), time.Time{}),
		add(true, now.Add(-48*time.Hour), now.Add(time.Minute)),
		add(false, now.Add(-time.Minute), time.Time{}),
	}
	add(true, now.Add(-48*time.Hour), now)                   // expired just now
	add(false, now.Add(-2*time.Hour), time.Time{})           // never verified
	add(false, now.Add(-time.Minute), now.Add(-time.Second)) // expired before it was verified

	n, err := a.PruneSubscriptions(ctx, now, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("pruned %d, want 3", n)
	}
	left, _ := a.Subscriptions(ctx, "")
	var ids []string
	for _, s := range left {
		ids = append(ids, s.ID)
	}
	slices.Sort(ids)
	slices.Sort(keep)
	if !slices.Equal(ids, keep) {
		t.Errorf("left %v, want %v", ids, keep)
	}
}

// A sealed value moved to another subscription's row does not open there.
func TestSubscriptionSealsAreTiedToTheirRow(t *testing.T) {
	ctx := context.Background()
	st, a := open(t)
	if _, err := a.AddDevice(ctx, "phone"); err != nil {
		t.Fatal(err)
	}
	id1, _ := a.AddSubscription(ctx, Subscription{Device: "phone", URL: "https://push.example.org/one", Code: "c"})
	id2, _ := a.AddSubscription(ctx, Subscription{Device: "phone", URL: "https://push.example.org/two", Code: "c"})
	if _, err := st.db.Exec("UPDATE push_subscriptions SET url = (SELECT url FROM push_subscriptions WHERE id = ?) WHERE id = ?", id1, id2); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Subscriptions(ctx, "phone"); err == nil {
		t.Error("a copied address opened in another row")
	}
}

func TestChangedAndStates(t *testing.T) {
	ctx := context.Background()
	_, a := open(t)
	before, err := a.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ch := a.Changed()
	select {
	case <-ch:
		t.Fatal("closed before any change")
	default:
	}

	err = a.Apply(ctx, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1, Added: []NewEmail{newEmail(1, "<a@example.org>")}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	default:
		t.Fatal("not closed by a change")
	}
	arrived, err := a.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if arrived.Email == before.Email || arrived.Mailbox == before.Mailbox || arrived.Thread == before.Thread || arrived.EmailDelivery == before.EmailDelivery {
		t.Errorf("states after new mail: %+v, before %+v", arrived, before)
	}

	// A write that changes nothing wakes nobody.
	ch = a.Changed()
	err = a.Apply(ctx, &Batch{
		Folders: inbox(),
		Syncs:   []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
		t.Error("closed by a write that changed nothing")
	default:
	}

	// A flag change moves the email state but not the delivery state.
	err = a.Apply(ctx, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 1,
		Changed: []FlagChange{{UID: 1, Flags: FlagSeen}}}}})
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	read, err := a.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if read.Email == arrived.Email || read.EmailDelivery != arrived.EmailDelivery {
		t.Errorf("states after a flag change: %+v, before %+v", read, arrived)
	}
}

// The delivery state stays where it is when the newest message is deleted
// and the log then forgets it, which takes the deletion of as many others
// as the log keeps track of after it, and moves on with the next message.
func TestDeliveryStateOutlivesTheNewestMessage(t *testing.T) {
	ctx := context.Background()
	st, a := open(t)
	st.tombstones = 2
	var older []NewEmail
	for uid := uint32(1); uid <= 4; uid++ {
		older = append(older, newEmail(uid, fmt.Sprintf("<%d@example.org>", uid)))
	}
	apply(t, a, &Batch{Folders: inbox(), Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 4, Added: older}}})
	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Added: []NewEmail{newEmail(5, "<5@example.org>")}}}})
	delivery := func() string {
		t.Helper()
		s, err := a.States(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s.EmailDelivery
	}
	arrived := delivery()

	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Vanished: []uint32{5}}}})
	for uid := uint32(1); uid <= 3; uid++ {
		apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 5, Vanished: []uint32{uid}}}})
	}
	if got := delivery(); got != arrived {
		t.Errorf("delivery state %s after deletions, want %s as before them", got, arrived)
	}
	// The log has still forgotten what it keeps no track of.
	if n := count(t, st, "SELECT count(*) FROM changes WHERE account = ? AND type = ? AND destroyed = 1", a.key, TypeEmail); n > 3 {
		t.Errorf("%d destroyed messages in the log", n)
	}

	apply(t, a, &Batch{Syncs: []FolderSync{{Name: "INBOX", UIDValidity: 1, SyncedUID: 6, Added: []NewEmail{newEmail(6, "<6@example.org>")}}}})
	if got := delivery(); got == arrived {
		t.Errorf("delivery state %s after new mail, as before it", got)
	}
}
