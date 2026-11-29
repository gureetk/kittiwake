package imapwatch

import (
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// nextKind waits for the next event of the given kind, skipping others.
func (r *run) nextKind(kind Kind) Event {
	r.t.Helper()
	deadline := time.After(patience)
	for {
		select {
		case e := <-r.events:
			if e.Kind == kind {
				return e
			}
		case <-deadline:
			r.t.Fatalf("no event of kind %d", kind)
		}
	}
}

// With Changes on, a deletion or a change of flags made by another client
// is reported, so that an index of the folder can catch up at once.
func TestReportsChanges(t *testing.T) {
	srv := imaptest.NewServer(t)
	first, second := srv.Deliver("INBOX"), srv.Deliver("INBOX")
	r := prepare(t, srv)
	r.opts.Changes = true
	r.start(nil)
	eventually(t, "the watcher to idle", func() bool { return srv.Idles() >= 1 })

	srv.SetFlags("INBOX", first, imap.FlagSeen)
	if e := r.nextKind(Changed); len(e.UIDs) != 0 || e.Folder != "INBOX" {
		t.Errorf("event %+v", e)
	}
	srv.Remove("INBOX", second)
	r.nextKind(Changed)

	// New mail is still new mail.
	uid := srv.Deliver("INBOX")
	if e := r.nextKind(NewMail); len(e.UIDs) != 1 || e.UIDs[0] != uid {
		t.Errorf("new mail %+v", e)
	}
}

// Without Changes, nothing is reported for them, as before.
func TestChangesAreOptIn(t *testing.T) {
	srv := imaptest.NewServer(t)
	first := srv.Deliver("INBOX")
	r := watch(t, srv, nil)
	eventually(t, "the watcher to idle", func() bool { return srv.Idles() >= 1 })
	srv.SetFlags("INBOX", first, imap.FlagSeen)
	srv.Remove("INBOX", first)
	uid := srv.Deliver("INBOX")
	e := <-r.events
	if e.Kind != NewMail || e.UIDs[0] != uid {
		t.Fatalf("first event %+v, want the new mail", e)
	}
}
