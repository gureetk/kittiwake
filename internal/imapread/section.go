package imapread

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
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
func (r *Reader) Open(ctx context.Context, name string, validity, uid uint32, s Section) (io.ReadCloser, error) {
	var c *conn
	for attempt := 0; ; attempt++ {
		got, reused, err := r.get(ctx)
		if err != nil {
			return nil, err
		}
		if _, err := got.examine(name, validity); err != nil {
			broken := got.Closed()
			r.put(got, broken)
			// A kept connection the server has dropped gets one more go
			// on a new one, as in with.
			if broken && reused && attempt == 0 && ctx.Err() == nil {
				continue
			}
			return nil, err
		}
		c = got
		break
	}

	item := &imap.FetchItemBodySection{Specifier: s.Specifier, Part: s.Part, Peek: true}
	if s.Length > 0 {
		item.Partial = &imap.SectionPartial{Offset: s.Offset, Size: s.Length}
	}
	sr := &sectionReader{r: r, c: c}
	sr.watchdog = time.AfterFunc(r.commandTimeout, c.Cut)
	sr.cmd = c.Client.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{item}})

	for {
		msg := sr.cmd.Next()
		if msg == nil {
			break
		}
		// The UID and the section may come in either order. Only a fetch of
		// this message carries a section, since nothing else asked for one;
		// a UID that says otherwise rules a message out.
		other := false
		for {
			it := msg.Next()
			if it == nil {
				break
			}
			switch it := it.(type) {
			case imapclient.FetchItemDataUID:
				other = uint32(it.UID) != uid
			case imapclient.FetchItemDataBodySection:
				if it.Literal == nil {
					continue
				}
				if other {
					if _, err := io.Copy(io.Discard, it.Literal); err != nil {
						sr.fail()
						return nil, errContent
					}
					continue
				}
				sr.body = it.Literal
				sr.watchdog.Reset(r.commandTimeout)
				return sr, nil
			}
		}
	}
	err := sr.cmd.Close()
	sr.watchdog.Stop()
	r.put(c, c.Closed())
	if err != nil {
		return nil, errContent
	}
	return nil, ErrNoMessage
}

// sectionReader hands out a section as it arrives.
type sectionReader struct {
	r        *Reader
	c        *conn
	cmd      *imapclient.FetchCommand
	body     io.Reader
	watchdog *time.Timer

	once sync.Once
	done bool // the whole section has been read
}

func (sr *sectionReader) Read(p []byte) (int, error) {
	n, err := sr.body.Read(p)
	sr.watchdog.Reset(sr.r.commandTimeout)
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
// the rest only to throw it away could take long.
func (sr *sectionReader) Close() error {
	sr.once.Do(func() {
		if !sr.done {
			sr.fail()
			return
		}
		err := sr.cmd.Close()
		sr.watchdog.Stop()
		sr.r.put(sr.c, err != nil || sr.c.Closed())
	})
	return nil
}

// fail cuts the connection and hands it back as broken.
func (sr *sectionReader) fail() {
	sr.watchdog.Stop()
	sr.c.Cut()
	sr.cmd.Close()
	sr.r.put(sr.c, true)
}
