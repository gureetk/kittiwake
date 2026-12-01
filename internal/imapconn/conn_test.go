package imapconn_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/imapconn"
	"github.com/gureetk/kittiwake/internal/imaptest"
)

func dial(t *testing.T, limit time.Duration) *imapconn.Conn {
	t.Helper()
	srv := imaptest.NewServer(t)
	c, err := imapconn.Dial(context.Background(), imapconn.Options{
		Addr: srv.Addr(), DialTimeout: 10 * time.Second, CommandTimeout: limit, TLSConfig: srv.TLSConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Login(imaptest.Username, imaptest.Password); err != nil {
		t.Fatal(err)
	}
	return c
}

// An exchange that takes longer than the limit ends the connection.
func TestDoCutsASilentExchange(t *testing.T) {
	c := dial(t, 100*time.Millisecond)
	err := c.Do("waiting", func() error {
		<-c.Client.Closed()
		return errors.New("the connection closed")
	})
	if !errors.Is(err, imapconn.ErrNoAnswer) {
		t.Fatalf("got %v, want ErrNoAnswer", err)
	}
	if !c.Closed() {
		t.Error("the connection counts as usable after it was cut")
	}
}

// An exchange that reports progress may take as long as it needs, and is
// cut off once the progress stops.
func TestDoMovingFollowsProgress(t *testing.T) {
	const limit = 300 * time.Millisecond
	c := dial(t, limit)
	started := time.Now()
	err := c.DoMoving("moving", func(more func(time.Duration)) error {
		for range 8 {
			time.Sleep(limit / 4)
			more(limit)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("an exchange that kept moving for %s was cut off: %v", time.Since(started), err)
	}
	if c.Closed() {
		t.Fatal("the connection ended although the exchange went well")
	}

	err = c.DoMoving("stalling", func(more func(time.Duration)) error {
		more(limit / 3)
		<-c.Client.Closed()
		return errors.New("the connection closed")
	})
	if !errors.Is(err, imapconn.ErrNoAnswer) {
		t.Fatalf("an exchange that stopped moving: %v, want ErrNoAnswer", err)
	}
}

// When an exchange ends in something other than the server's answer, there
// is no telling what the server expects next: the connection is not to be
// used again. A plain refusal leaves it as it was.
func TestAnUncleanExchangeEndsTheConnection(t *testing.T) {
	c := dial(t, 10*time.Second)
	err := c.Do("opening a folder", func() error {
		_, err := c.Client.Select("No such folder", nil).Wait()
		return err
	})
	var refused *imapconn.ServerError
	if !errors.As(err, &refused) {
		t.Fatalf("a missing folder: %v, want the server's refusal", err)
	}
	if c.Closed() {
		t.Fatal("the connection ended after a plain refusal")
	}

	if err := c.Do("failing", func() error { return errors.New("half a command went out") }); err == nil {
		t.Fatal("no error")
	}
	if !c.Closed() {
		t.Error("the connection counts as usable after an exchange that went wrong")
	}
}
