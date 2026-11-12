package imapwatch

import (
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// These tests use hand-written server replies, for behaviour the full test
// server cannot be made to show.

const (
	greeting     = "* OK [CAPABILITY IMAP4rev1] ready"
	loggedIn     = "{tag} OK [CAPABILITY IMAP4rev1 IDLE] logged in"
	loggedInBare = "{tag} OK [CAPABILITY IMAP4rev1] logged in"
)

// folderOf answers EXAMINE for a folder holding count messages, the newest
// of which has UID count.
func folderOf(count int) []string {
	return []string{
		fmt.Sprintf("* %d EXISTS", count),
		"* 0 RECENT",
		"* OK [UIDVALIDITY 7] UIDs valid",
		fmt.Sprintf("* OK [UIDNEXT %d] predicted next UID", count+1),
		"* FLAGS (\\Seen)",
		"{tag} OK [READ-ONLY] EXAMINE completed",
	}
}

func TestNeedsIdle(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(greeting)
		c.Serve(func(name, _ string) []string {
			if name == "LOGIN" {
				return []string{loggedInBare}
			}
			return nil
		})
	})
	r := watch(t, srv, nil)

	r.logged("does not support IDLE")
	time.Sleep(50 * time.Millisecond)
	if n := srv.Connections(); n != 1 {
		t.Errorf("%d connections to a server that cannot do IDLE, want 1", n)
	}
	if n := srv.Count("EXAMINE"); n != 0 {
		t.Errorf("the folder was opened %d times, want none", n)
	}
}

func TestKeepsThePasswordWhenLoginIsDisabled(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send("* OK [CAPABILITY IMAP4rev1 LOGINDISABLED] ready")
		c.Serve(func(string, string) []string { return nil })
	})
	r := watch(t, srv, nil)

	r.logged("no way to log in")
	if srv.Count("LOGIN") != 0 || srv.Count("AUTHENTICATE") != 0 {
		t.Error("the password was sent to a server that had disabled logins")
	}
}

func TestTemporaryRefusalsAreRetriedSoon(t *testing.T) {
	var connections atomic.Int64
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		n := connections.Add(1)
		if n == 1 {
			c.Send("* BYE too busy, try again")
			return
		}
		c.Send(greeting)
		c.Serve(func(name, _ string) []string {
			switch name {
			case "LOGIN":
				if n == 2 {
					return []string{"{tag} NO [UNAVAILABLE] the login service is down"}
				}
				return []string{loggedIn}
			case "EXAMINE":
				return folderOf(0)
			case "UID SEARCH":
				return []string{"* SEARCH", "{tag} OK done"}
			}
			return nil
		})
	})
	// A persistent failure would wait an hour here, so getting as far as
	// IDLE shows that neither refusal was treated as one.
	watch(t, srv, nil)

	eventually(t, "IDLE on the third connection", func() bool { return srv.Count("IDLE") >= 1 })
	if n := srv.Connections(); n != 3 {
		t.Errorf("%d connections, want 3", n)
	}
}

func TestRepeatedCountsDoNotCauseALoop(t *testing.T) {
	// Some servers repeat the message count after every command. That is
	// not news, and reacting to it would mean checking for mail in a loop.
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(greeting)
		c.Serve(func(name, _ string) []string {
			switch name {
			case "LOGIN":
				return []string{loggedIn}
			case "EXAMINE":
				return folderOf(3)
			case "UID SEARCH":
				return []string{"* 3 EXISTS", "* SEARCH 3", "{tag} OK done"}
			case "IDLE":
				return []string{"+ idling", "* 3 EXISTS"}
			case "DONE":
				return []string{"* 3 EXISTS", "{tag} OK done"}
			}
			return nil
		})
	})
	r := watch(t, srv, nil)

	eventually(t, "IDLE", func() bool { return srv.Count("IDLE") >= 1 })
	r.quiet(100 * time.Millisecond)
	if n := srv.Count("UID SEARCH"); n != 1 {
		t.Errorf("%d searches with nothing new, want 1", n)
	}
}

func TestWorksWithoutUIDNEXT(t *testing.T) {
	// The folder holds two messages, the newest with UID 8. The server does
	// not say what the next UID will be, sends some idle chatter, and then
	// announces a third message, which gets UID 9.
	var announced atomic.Bool
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(greeting)
		c.Serve(func(name, args string) []string {
			switch name {
			case "LOGIN":
				return []string{loggedIn}
			case "EXAMINE":
				return []string{"* 2 EXISTS", "* OK [UIDVALIDITY 7] UIDs valid", "{tag} OK [READ-ONLY] done"}
			case "UID SEARCH":
				if announced.Load() && args != "UID *" {
					return []string{"* SEARCH 9", "{tag} OK done"}
				}
				return []string{"* SEARCH 8", "{tag} OK done"}
			case "IDLE":
				if announced.CompareAndSwap(false, true) {
					return []string{"+ idling", "* OK Still here", "* FLAGS (\\Seen \\Deleted)", "* 3 EXISTS"}
				}
			}
			return nil
		})
	})
	r := watch(t, srv, nil)

	select {
	case e := <-r.events:
		if e.UIDValidity != 7 || !reflect.DeepEqual(e.UIDs, []uint32{9}) {
			t.Errorf("got %+v, want UID 9 under UIDVALIDITY 7", e)
		}
	case <-time.After(patience):
		t.Fatal("the message was not reported")
	}
	r.quiet(50 * time.Millisecond)
}

func TestGivesUpOnASilentGreeting(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Command() // say nothing and wait for the client to leave
	})
	r := watch(t, srv, func(w *Watcher) { w.commandTimeout = 50 * time.Millisecond })

	r.logged("no answer from the server")
	eventually(t, "a second attempt", func() bool { return srv.Connections() >= 2 })
}

func TestAcceptsAConnectionThatIsAlreadyLoggedIn(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send("* PREAUTH [CAPABILITY IMAP4rev1 IDLE] logged in as user")
		c.Serve(func(name, _ string) []string {
			switch name {
			case "EXAMINE":
				return folderOf(0)
			case "UID SEARCH":
				return []string{"* SEARCH", "{tag} OK done"}
			}
			return nil
		})
	})
	watch(t, srv, nil)

	eventually(t, "IDLE", func() bool { return srv.Count("IDLE") >= 1 })
	if srv.Count("LOGIN") != 0 || srv.Count("AUTHENTICATE") != 0 {
		t.Error("the password was sent although the server had not asked for a login")
	}
}

func TestNeedsTheCapabilityList(t *testing.T) {
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send("* OK ready")
		c.Serve(func(string, string) []string { return nil }) // CAPABILITY gets a bare OK
	})
	r := watch(t, srv, nil)

	r.logged("did not list any")
	if srv.Count("LOGIN") != 0 || srv.Count("AUTHENTICATE") != 0 {
		t.Error("the password was sent without knowing how the server accepts logins")
	}
}

func TestStartsOverWhenNumberingMovesBackwards(t *testing.T) {
	// The first connection sees a folder whose newest message has UID 9 and
	// is then cut. The second finds the same folder, by its UIDVALIDITY, with
	// UID 4 as the newest, which a well-behaved server never does. A fifth
	// message then arrives.
	var connections atomic.Int64
	var announced atomic.Bool
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		first := connections.Add(1) == 1
		c.Send(greeting)
		c.Serve(func(name, _ string) []string {
			switch name {
			case "LOGIN":
				return []string{loggedIn}
			case "EXAMINE":
				if first {
					return folderOf(9)
				}
				return folderOf(4)
			case "UID SEARCH":
				switch {
				case first:
					return []string{"* SEARCH 9", "{tag} OK done"}
				case announced.Load():
					return []string{"* SEARCH 5", "{tag} OK done"}
				}
				return []string{"* SEARCH 4", "{tag} OK done"}
			case "IDLE":
				if first {
					c.Close()
					return []string{}
				}
				if announced.CompareAndSwap(false, true) {
					return []string{"+ idling", "* 5 EXISTS"}
				}
			}
			return nil
		})
	})
	r := watch(t, srv, nil)

	// UID 5 is below what the first connection saw, so it is only reported
	// if the watcher started over.
	if got := r.collect(1); got[0] != 5 {
		t.Errorf("got UID %d, want 5", got[0])
	}
	r.logged("backwards")
}

func TestStopsSearchingWhenUIDsRunOut(t *testing.T) {
	// A folder can number its messages up to 4294967295 and no further. The
	// last possible message arrives, and after that the server claims that
	// yet another one has.
	const last = "4294967295"
	var idles atomic.Int64
	srv := imaptest.NewScripted(t, func(c *imaptest.Conn) {
		c.Send(greeting)
		c.Serve(func(name, _ string) []string {
			switch name {
			case "LOGIN":
				return []string{loggedIn}
			case "EXAMINE":
				return []string{"* 1 EXISTS", "* OK [UIDVALIDITY 7] UIDs valid", "* OK [UIDNEXT " + last + "] predicted next UID", "{tag} OK [READ-ONLY] done"}
			case "UID SEARCH":
				if idles.Load() == 0 {
					return []string{"* SEARCH 4294967294", "{tag} OK done"}
				}
				return []string{"* SEARCH " + last, "{tag} OK done"}
			case "IDLE":
				return []string{"+ idling", fmt.Sprintf("* %d EXISTS", idles.Add(1)+1)}
			}
			return nil
		})
	})
	r := watch(t, srv, nil)

	if got := r.collect(1); got[0] != 4294967295 {
		t.Errorf("got UID %d, want %s", got[0], last)
	}
	eventually(t, "two more rounds of IDLE", func() bool { return srv.Count("IDLE") >= 3 })
	r.quiet(50 * time.Millisecond)
	if n := srv.Count("UID SEARCH"); n != 2 {
		t.Errorf("%d searches, want 2: none once the last UID has been seen", n)
	}
}
