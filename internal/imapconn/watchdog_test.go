package imapconn

import (
	"net"
	"testing"
	"time"
)

// watched returns a connection with a watchdog on it that does not go off
// by itself, and a function that makes it act as its timer would on going
// off now, whenever that is.
func watched(t *testing.T) (*Conn, *Watchdog, func()) {
	t.Helper()
	near, far := net.Pipe()
	t.Cleanup(func() { near.Close(); far.Close() })
	c := &Conn{conn: near}
	w := c.Watch(time.Hour)
	t.Cleanup(func() { w.Stop() })
	goOff := func() {
		w.mu.Lock()
		w.until = time.Now()
		w.mu.Unlock()
		w.expire()
	}
	return c, w, goOff
}

// A watchdog that runs out of time cuts the connection, and says so.
func TestAWatchdogThatGoesOffCuts(t *testing.T) {
	c, w, goOff := watched(t)
	goOff()
	if !c.spoiled.Load() {
		t.Error("the connection was not cut")
	}
	if w.More(time.Hour) {
		t.Error("more time was given after the watchdog went off")
	}
	if !w.Stop() {
		t.Error("Stop does not report that the watchdog went off")
	}
}

// Once Stop has said that the watchdog did not go off, it never does, even
// if its timer went off as Stop was called and its function runs after.
func TestAStoppedWatchdogNeverCuts(t *testing.T) {
	c, w, goOff := watched(t)
	if w.Stop() {
		t.Fatal("Stop reports a watchdog that went off")
	}
	goOff()
	if c.spoiled.Load() {
		t.Error("the connection was cut after Stop reported that it would not be")
	}
	if w.More(time.Hour) {
		t.Error("more time was given after Stop")
	}
}

// More time given after the timer went off, but before its function ran,
// counts: the function finds the time not yet up and leaves the
// connection alone.
func TestMoreTimeAfterTheTimerWentOffCounts(t *testing.T) {
	c, w, _ := watched(t)
	w.mu.Lock()
	w.until = time.Now() // the timer has gone off
	w.mu.Unlock()
	if !w.More(time.Hour) {
		t.Fatal("no more time given before the watchdog went off")
	}
	w.expire() // its function runs only now
	if c.spoiled.Load() {
		t.Error("the connection was cut although more time was given")
	}
	if w.Stop() {
		t.Error("Stop reports a watchdog that went off")
	}
}
