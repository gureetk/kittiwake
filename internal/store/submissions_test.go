package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestSubmissions(t *testing.T) {
	st, a := open(t)
	ctx := context.Background()
	start, err := a.State(ctx, TypeEmailSubmission)
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Now().Truncate(time.Millisecond)
	id, err := a.AddSubmission(ctx, Submission{
		Identity: "i1", Email: "e1", Thread: "t1", SendAt: sent,
		MailFrom: "me@example.org", RcptTo: []string{"you@example.net"},
		Delivery: map[string]Delivery{"you@example.net": {SMTPReply: "250 2.0.0 queued", Delivered: "queued", Displayed: "unknown"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := a.Submissions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("submissions %+v", list)
	}
	got := list[0]
	if got.ID != id || got.Identity != "i1" || got.Email != "e1" || got.Thread != "t1" || !got.SendAt.Equal(sent) ||
		got.MailFrom != "me@example.org" || len(got.RcptTo) != 1 || got.Delivery["you@example.net"].Delivered != "queued" {
		t.Errorf("submission %+v", got)
	}
	ch, err := a.Changes(ctx, TypeEmailSubmission, start, 0)
	if err != nil || len(ch.Created) != 1 || ch.Created[0] != id {
		t.Errorf("changes %+v, %v", ch, err)
	}

	// One older than a week is forgotten when the next is added.
	old, err := a.AddSubmission(ctx, Submission{Identity: "i1", Email: "e0", Thread: "t0", SendAt: time.Now().Add(-SubmissionLife - time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if list, _ := a.Submissions(ctx); len(list) != 2 || list[0].ID != old {
		t.Fatalf("before pruning %+v", list)
	}
	state, _ := a.State(ctx, TypeEmailSubmission)
	if _, err := a.AddSubmission(ctx, Submission{Identity: "i1", Email: "e2", Thread: "t2"}); err != nil {
		t.Fatal(err)
	}
	// The two that are left may have been sent within the same
	// millisecond, so nothing is said of their order.
	list, _ = a.Submissions(ctx)
	has := func(id string) bool {
		return slices.ContainsFunc(list, func(s Submission) bool { return s.ID == id })
	}
	if len(list) != 2 || !has(id) || has(old) {
		t.Errorf("after pruning %+v", list)
	}
	ch, _ = a.Changes(ctx, TypeEmailSubmission, state, 0)
	if len(ch.Destroyed) != 1 || ch.Destroyed[0] != old || len(ch.Created) != 1 {
		t.Errorf("changes %+v", ch)
	}

	if err := a.RemoveSubmission(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveSubmission(ctx, id); !errors.Is(err, ErrNoSubmission) {
		t.Errorf("removing again: %v", err)
	}
	other, _ := st.Account(ctx, "work")
	if list, _ := other.Submissions(ctx); len(list) != 0 {
		t.Errorf("another account sees %+v", list)
	}
}
