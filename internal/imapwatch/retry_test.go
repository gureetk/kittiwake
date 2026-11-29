package imapwatch

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func testPolicy() retryPolicy {
	return retryPolicy{
		min:         time.Second,
		max:         8 * time.Second,
		slowMin:     time.Minute,
		slowMax:     4 * time.Minute,
		stableAfter: time.Minute,
		jitter:      func(d time.Duration) time.Duration { return d },
	}
}

func TestRetryDoublesUpToTheLimit(t *testing.T) {
	state := retryState{policy: testPolicy()}
	want := []time.Duration{1, 2, 4, 8, 8, 8}
	for i, w := range want {
		if got := state.next(false, 0); got != w*time.Second {
			t.Errorf("failure %d: wait %s, want %s", i+1, got, w*time.Second)
		}
	}
}

func TestRetryIsSlowForPersistentFailures(t *testing.T) {
	state := retryState{policy: testPolicy()}
	want := []time.Duration{1, 2, 4, 4}
	for i, w := range want {
		if got := state.next(true, 0); got != w*time.Minute {
			t.Errorf("failure %d: wait %s, want %s", i+1, got, w*time.Minute)
		}
	}
}

func TestRetryStartsOverAfterAStableConnection(t *testing.T) {
	state := retryState{policy: testPolicy()}
	state.next(false, 0)
	state.next(false, 0)

	// A connection that fails soon after it was made is no reason to hurry.
	if got := state.next(false, 59*time.Second); got != 4*time.Second {
		t.Errorf("after a short connection: wait %s, want 4s", got)
	}
	if got := state.next(false, time.Minute); got != time.Second {
		t.Errorf("after a stable connection: wait %s, want 1s", got)
	}
}

func TestRetryCountsEachKindOfFailureSeparately(t *testing.T) {
	state := retryState{policy: testPolicy()}
	state.next(false, 0)
	state.next(false, 0)
	state.next(false, 0)

	if got := state.next(true, 0); got != time.Minute {
		t.Errorf("first persistent failure: wait %s, want 1m", got)
	}
	if got := state.next(false, 0); got != time.Second {
		t.Errorf("first network failure after it: wait %s, want 1s", got)
	}
}

func TestJitterStaysWithinAFifth(t *testing.T) {
	const d = 10 * time.Second
	for range 1000 {
		if got := jitter(d); got < 8*time.Second || got > 12*time.Second {
			t.Fatalf("jitter(%s) = %s", d, got)
		}
	}
}

func TestPersistentSurvivesWrapping(t *testing.T) {
	inner := errors.New("rejected")
	err := fmt.Errorf("context: %w", persistent(inner))
	if !isPersistent(err) {
		t.Error("a wrapped persistent error was not recognised")
	}
	if !errors.Is(err, inner) {
		t.Error("the cause was lost")
	}
	if isPersistent(inner) {
		t.Error("a plain error was taken for a persistent one")
	}
}
