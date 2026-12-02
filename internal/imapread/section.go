package imapread

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/gureetk/kittiwake/internal/imapconn"
)

// ErrNoMessage is returned by Open for a message that is not in the folder.
var ErrNoMessage = errors.New("the message is not in the folder")

// Section names part of a message, as IMAP does.
type Section struct {
	// Part is the path to a MIME part: nil for the whole message, [1] for
	// the first part, [2 1] for the first part within the second.
	Part []int

	// Specifier is empty for the part's content, or one of HEADER, TEXT and
	// MIME.
	Specifier imap.PartSpecifier

	// Offset and Length ask for a stretch of the section only, when Length
	// is above zero.
	Offset, Length int64
}

// Open reads a section of a message as it arrives. The connection it uses
// is held until the returned reader is closed, so close it promptly.
//
// A transfer that stalls is cut off after the command time limit, counted
// from the last data received.
//
// A section never changes, so the folder is not opened again where the
// connection already has it open (see conn.holds).
func (r *Reader) Open(ctx context.Context, name string, validity, uid uint32, s Section) (io.ReadCloser, error) {
	item := &imap.FetchItemBodySection{Specifier: s.Specifier, Part: s.Part, Peek: true}
	if s.Length > 0 {
		item.Partial = &imap.SectionPartial{Offset: s.Offset, Size: s.Length}
	}
	for attempt := 0; ; attempt++ {
		c, kept, err := r.get(ctx)
		if err != nil {
			return nil, err
		}
		sr, err := r.openOn(c, name, validity, uid, item)
		if err == nil {
			return sr, nil
		}
		broken := c.Closed()
		r.put(c, broken)
		// A kept connection the server has dropped gets one more go on a
		// new one, as in with.
		if broken && kept && attempt == 0 && ctx.Err() == nil {
			continue
		}
		return nil, err
	}
}

// openOn starts reading a section on c, opening the folder first unless c
// holds it already. On success the returned reader holds c; otherwise c is
// the caller's to hand back.
func (r *Reader) openOn(c *conn, name string, validity, uid uint32, item *imap.FetchItemBodySection) (*sectionReader, error) {
	reused := c.holds(name, validity, uid)
	if !reused {
		if _, err := c.examine(name, validity); err != nil {
			return nil, err
		}
	}
	// As for Structure; see recheck.
	sr, refused, err := r.fetchSection(c, uid, item)
	if reused && err == nil && sr.size == 0 {
		// Nothing at all is what some servers send for a message that has
		// gone since the folder was opened, where others send no answer or
		// refuse (RFC 2180, 4.1). It is not believed of a folder that was
		// not opened afresh either. A section that really is empty is
		// empty the second time too.
		sr.end()
		refused, err = true, errContent
	}
	if reused && (refused || errors.Is(err, ErrNoMessage)) {
		if _, err := c.examine(name, validity); err != nil {
			return nil, err
		}
		sr, _, err = r.fetchSection(c, uid, item)
	}
	return sr, err
}

// fetchSection asks for a section in the folder that is open, and returns
// a reader once its content starts to arrive. refused reports that the
// server answered the fetch with NO or BAD.
func (r *Reader) fetchSection(c *conn, uid uint32, item *imap.FetchItemBodySection) (sr *sectionReader, refused bool, err error) {
	sr = &sectionReader{r: r, c: c}
	sr.watchdog = c.Watch(r.commandTimeout)
	sr.cmd = c.Client.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{item}})

	// The library hands a fetch by UID only the answers that carry a UID
	// it asked for, so a section that arrives here is this message's.
	for {
		msg := sr.cmd.Next()
		if msg == nil {
			break
		}
		for {
			it := msg.Next()
			if it == nil {
				break
			}
			if section, ok := it.(imapclient.FetchItemDataBodySection); ok && section.Literal != nil {
				sr.body, sr.size = section.Literal, section.Literal.Size()
				sr.watchdog.More(r.commandTimeout)
				return sr, false, nil
			}
		}
	}
	err = sr.cmd.Close()
	sr.watchdog.Stop()
	if err != nil {
		c.forget()
		var answer *imap.Error
		refused = errors.As(err, &answer) && (answer.Type == imap.StatusResponseTypeNo || answer.Type == imap.StatusResponseTypeBad)
		if !refused {
			// Anything but an answer from the server leaves the connection
			// in no state to go on with, and it is ended here, as
			// imapconn.Conn.Do ends one. The library may report the failure
			// a moment before it reports the connection closed, and Open
			// goes by the connection being closed when it decides to ask
			// again on a new one.
			c.Cut()
		}
		return nil, refused, errContent
	}
	return nil, false, ErrNoMessage
}

// sectionReader hands out a section as it arrives.
type sectionReader struct {
	r        *Reader
	c        *conn
	cmd      *imapclient.FetchCommand
	body     io.Reader
	size     int64 // of the section, as the server announced it
	got      int64 // how much of it has been read
	watchdog *imapconn.Watchdog

	once  sync.Once
	done  bool // the whole section has been read
	short bool // the connection ended before the section did
}

func (sr *sectionReader) Read(p []byte) (int, error) {
	n, err := sr.body.Read(p)
	sr.got += int64(n)
	sr.watchdog.More(sr.r.commandTimeout)
	if errors.Is(err, io.EOF) && sr.got < sr.size {
		// The library ends a section where the connection ends, as if
		// that were the end of it.
		sr.short = true
		return n, errContent
	}
	if errors.Is(err, io.EOF) {
		sr.done = true
		return n, io.EOF
	}
	if err != nil {
		// The library's own account of the failure may quote some of the
		// message.
		return n, errContent
	}
	return n, nil
}

// Close ends the transfer. A section that was read to the end leaves the
// connection fit for more work; one that was not is cut off, since reading
// the rest only to throw it away could take long. It reports a transfer
// that did not end as it should have, in case what was read is not to be
// relied on.
func (sr *sectionReader) Close() error {
	var err error
	sr.once.Do(func() {
		if !sr.done {
			sr.fail()
			return
		}
		broken := sr.end() != nil
		if broken {
			err = errContent
		}
		sr.r.put(sr.c, broken || sr.c.Closed())
	})
	return err
}

// end finishes the command once the section has been read, and reports
// how it ended. The connection stays with the reader.
func (sr *sectionReader) end() error {
	err := sr.cmd.Close()
	sr.watchdog.Stop()
	return err
}

// fail cuts the connection and hands it back as broken.
func (sr *sectionReader) fail() {
	sr.watchdog.Stop()
	sr.c.Cut()
	if sr.short {
		// The library goes on reading the connection once a section has
		// ended, and Close would read the rest of this one at the same
		// time. With the connection cut, the library soon stops.
		<-sr.c.Client.Closed()
	}
	sr.cmd.Close()
	sr.r.put(sr.c, true)
}
