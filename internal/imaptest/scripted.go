package imaptest

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Scripted is a server that says exactly what a test tells it to.
type Scripted struct {
	ln       net.Listener
	creds    credentials
	accepted atomic.Int64

	mu       sync.Mutex
	commands []string
	conns    []net.Conn
}

// NewScripted starts a server that calls serve for each connection and
// closes the connection when serve returns. It stops when the test ends.
func NewScripted(tb testing.TB, serve func(*Conn)) *Scripted {
	tb.Helper()
	s := &Scripted{creds: newCredentials(tb)}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", s.creds.server)
	if err != nil {
		tb.Fatal(err)
	}
	s.ln = ln

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				serve(&Conn{srv: s, conn: conn, r: bufio.NewReader(conn)})
			}()
		}
	}()

	tb.Cleanup(func() {
		ln.Close()
		s.mu.Lock()
		for _, conn := range s.conns {
			conn.Close()
		}
		s.mu.Unlock()
		wg.Wait()
	})
	return s
}

// Addr returns the server's address as host:port.
func (s *Scripted) Addr() string { return s.ln.Addr().String() }

// TLSConfig returns client settings that trust the server's certificate.
func (s *Scripted) TLSConfig() *tls.Config { return s.creds.client() }

// Connections returns how many connections the server has accepted.
func (s *Scripted) Connections() int { return int(s.accepted.Load()) }

// Count returns how many times clients have sent the named command, such
// as "LOGIN" or "UID SEARCH".
func (s *Scripted) Count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.commands {
		if c == name {
			n++
		}
	}
	return n
}

// Conn is one client connection to a Scripted server.
type Conn struct {
	srv  *Scripted
	conn net.Conn
	r    *bufio.Reader
}

// Send writes lines to the client. Write errors are ignored: a client that
// has gone away shows up as Command returning false.
func (c *Conn) Send(lines ...string) {
	for _, line := range lines {
		c.conn.Write([]byte(line + "\r\n"))
	}
}

// Close cuts the connection without a goodbye. Serve returns once it
// notices.
func (c *Conn) Close() { c.conn.Close() }

// LiteralSize returns the size of the literal that a command's arguments
// announce at their end, as in "INBOX {310}", and false if they announce
// none. The client sends the literal once it is told to go on, and ends the
// command with a line break after it.
func LiteralSize(args string) (int, bool) {
	open := strings.LastIndexByte(args, '{')
	if open < 0 || !strings.HasSuffix(args, "}") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(args[open+1:len(args)-1], "+"))
	return n, err == nil && n >= 0
}

// Continue tells the client to go on and send the literal it announced.
func (c *Conn) Continue() { c.Send("+ go ahead") }

// Discard reads up to n bytes of what the client sends next, such as a
// literal, and throws them away. It returns how many arrived, which is
// fewer if the client went away.
func (c *Conn) Discard(n int) int {
	got, _ := io.CopyN(io.Discard, c.r, int64(n))
	return int(got)
}

// Command reads the next command. The name is in upper case, with "UID"
// commands as "UID SEARCH" and the like, and the line that ends IDLE as
// "DONE" with no tag. ok is false once the client has gone.
func (c *Conn) Command() (tag, name, args string, ok bool) {
	line, err := c.r.ReadString('\n')
	if err != nil {
		return "", "", "", false
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "DONE" {
		name = "DONE"
	} else {
		tag, line, _ = strings.Cut(line, " ")
		name, args, _ = strings.Cut(line, " ")
		name = strings.ToUpper(name)
		if name == "UID" {
			var sub string
			sub, args, _ = strings.Cut(args, " ")
			name += " " + strings.ToUpper(sub)
		}
	}

	c.srv.mu.Lock()
	c.srv.commands = append(c.srv.commands, name)
	c.srv.mu.Unlock()
	return tag, name, args, true
}

// Serve answers commands until the client logs out or goes away.
//
// reply returns the lines to send for a command, in which "{tag}" stands
// for the command's tag. Returning nil asks for the usual answer: a plain
// OK, a continuation for IDLE, and a goodbye for LOGOUT. Returning an empty
// slice sends nothing at all, which leaves the client waiting.
//
// The command that ends IDLE reaches reply as "DONE", and "{tag}" in its
// answer stands for the tag of the IDLE it ends.
func (c *Conn) Serve(reply func(name, args string) []string) {
	var idleTag string
	for {
		tag, name, args, ok := c.Command()
		if !ok {
			return
		}
		switch name {
		case "IDLE":
			idleTag = tag
		case "DONE":
			tag = idleTag
		}

		lines := reply(name, args)
		if lines == nil {
			switch name {
			case "IDLE":
				lines = []string{"+ idling"}
			case "LOGOUT":
				lines = []string{"* BYE logging out", "{tag} OK done"}
			default:
				lines = []string{"{tag} OK done"}
			}
		}
		for _, line := range lines {
			c.Send(strings.ReplaceAll(line, "{tag}", tag))
		}
		if name == "LOGOUT" {
			return
		}
	}
}
