package jmapmail

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"html"
	"io"
	"mime"
	"mime/quotedprintable"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/charset"
)

// part is one MIME part of a message, as the server describes it. Its
// section is how IMAP names it, such as "1" or "2.1", and is also its JMAP
// partId. A multipart has no section of its own.
type part struct {
	Section     string            `json:"s,omitempty"`
	Type        string            `json:"t"` // as in "text/plain", in lower case
	Params      map[string]string `json:"p,omitempty"`
	ID          string            `json:"i,omitempty"`
	Encoding    string            `json:"e,omitempty"` // in lower case
	Size        int64             `json:"z,omitempty"` // as stored, before decoding
	Disposition string            `json:"d,omitempty"`
	DispParams  map[string]string `json:"dp,omitempty"`
	Language    []string          `json:"l,omitempty"`
	Location    string            `json:"o,omitempty"`
	Sub         []*part           `json:"c,omitempty"`
}

// fromStructure turns the server's BODYSTRUCTURE into parts.
func fromStructure(bs imap.BodyStructure) *part {
	return convert(bs, nil, true)
}

func convert(bs imap.BodyStructure, path []int, root bool) *part {
	switch bs := bs.(type) {
	case *imap.BodyStructureMultiPart:
		p := &part{Type: "multipart/" + strings.ToLower(bs.Subtype)}
		if bs.Extended != nil {
			p.Params = lower(bs.Extended.Params)
			if bs.Extended.Disposition != nil {
				p.Disposition = strings.ToLower(bs.Extended.Disposition.Value)
				p.DispParams = lower(bs.Extended.Disposition.Params)
			}
			p.Language, p.Location = bs.Extended.Language, bs.Extended.Location
		}
		for i, child := range bs.Children {
			p.Sub = append(p.Sub, convert(child, append(append([]int{}, path...), i+1), false))
		}
		return p
	case *imap.BodyStructureSinglePart:
		if root {
			path = []int{1} // a message that is not multipart has its body as part 1
		}
		p := &part{
			Section:  sectionName(path),
			Type:     strings.ToLower(bs.Type + "/" + bs.Subtype),
			Params:   lower(bs.Params),
			ID:       bs.ID,
			Encoding: strings.ToLower(bs.Encoding),
			Size:     int64(bs.Size),
		}
		if bs.Extended != nil {
			if bs.Extended.Disposition != nil {
				p.Disposition = strings.ToLower(bs.Extended.Disposition.Value)
				p.DispParams = lower(bs.Extended.Disposition.Params)
			}
			p.Language, p.Location = bs.Extended.Language, bs.Extended.Location
		}
		return p
	}
	return &part{Type: "application/octet-stream", Section: sectionName(path)}
}

func lower(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}

func sectionName(path []int) string {
	s := make([]string, len(path))
	for i, n := range path {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ".")
}

// sectionPath turns a section name back into its path.
func sectionPath(s string) ([]int, bool) {
	var path []int
	for _, n := range strings.Split(s, ".") {
		i, err := strconv.Atoi(n)
		if err != nil || i <= 0 || strconv.Itoa(i) != n {
			return nil, false
		}
		path = append(path, i)
	}
	return path, len(path) > 0
}

func (p *part) multipart() bool { return strings.HasPrefix(p.Type, "multipart/") }

// name is the part's file name, from Content-Disposition or Content-Type.
func (p *part) name() string {
	n := p.DispParams["filename"]
	if n == "" {
		n = p.Params["name"]
	}
	if n == "" {
		return ""
	}
	// Some software writes encoded words where RFC 2231 says otherwise.
	if decoded, err := wordDecoder.DecodeHeader(n); err == nil {
		n = decoded
	}
	return strings.ToValidUTF8(n, "\ufffd")
}

// charset is the part's character set, as RFC 8621 defines it: for text,
// the parameter or the default of us-ascii; for anything else, none.
func (p *part) charset() string {
	if !strings.HasPrefix(p.Type, "text/") {
		return ""
	}
	if c := p.Params["charset"]; c != "" {
		return c
	}
	return "us-ascii"
}

// decodedSize estimates the size of the part's content once its transfer
// encoding is taken off. The server gives only the size as stored; base64
// adds a third and a line break every 76 characters.
func (p *part) decodedSize() int64 {
	switch p.Encoding {
	case "base64":
		return p.Size * 76 / 78 * 3 / 4
	default:
		return p.Size
	}
}

// find returns the part with the given section.
func (p *part) find(section string) *part {
	if p.Section == section && !p.multipart() {
		return p
	}
	for _, s := range p.Sub {
		if f := s.find(section); f != nil {
			return f
		}
	}
	return nil
}

// leaves lists every part that is not a multipart.
func (p *part) leaves() []*part {
	if !p.multipart() {
		return []*part{p}
	}
	var out []*part
	for _, s := range p.Sub {
		out = append(out, s.leaves()...)
	}
	return out
}

// bodies sorts a message's parts into text body, HTML body and attachments,
// by the algorithm in RFC 8621, section 4.1.4.
func bodies(root *part) (text, htmlBody, attachments []*part) {
	text, htmlBody, attachments = []*part{}, []*part{}, []*part{}
	parseStructure([]*part{root}, "mixed", false, &text, &htmlBody, &attachments)
	return text, htmlBody, attachments
}

func isInlineMedia(t string) bool {
	return strings.HasPrefix(t, "image/") || strings.HasPrefix(t, "audio/") || strings.HasPrefix(t, "video/")
}

// parseStructure follows the reference code in RFC 8621. A nil slice
// pointer stands for the code's null: a list that no longer collects
// parts in this branch of the tree.
func parseStructure(parts []*part, multipartType string, inAlternative bool, textBody, htmlBody, attachments *[]*part) {
	textLength, htmlLength := -1, -1
	if textBody != nil {
		textLength = len(*textBody)
	}
	if htmlBody != nil {
		htmlLength = len(*htmlBody)
	}
	for i, p := range parts {
		isMultipart := p.multipart()
		isInline := p.Disposition != "attachment" &&
			(p.Type == "text/plain" || p.Type == "text/html" || isInlineMedia(p.Type)) &&
			(i == 0 || (multipartType != "related" && (isInlineMedia(p.Type) || p.name() == "")))
		switch {
		case isMultipart:
			sub := strings.TrimPrefix(p.Type, "multipart/")
			parseStructure(p.Sub, sub, inAlternative || sub == "alternative", textBody, htmlBody, attachments)
		case isInline:
			if multipartType == "alternative" {
				switch p.Type {
				case "text/plain":
					if textBody != nil {
						*textBody = append(*textBody, p)
					}
				case "text/html":
					if htmlBody != nil {
						*htmlBody = append(*htmlBody, p)
					}
				default:
					*attachments = append(*attachments, p)
				}
				continue
			}
			// As in the reference code, a list set aside here stays set
			// aside for the rest of this call.
			if inAlternative {
				if p.Type == "text/plain" {
					htmlBody = nil
				}
				if p.Type == "text/html" {
					textBody = nil
				}
			}
			if textBody != nil {
				*textBody = append(*textBody, p)
			}
			if htmlBody != nil {
				*htmlBody = append(*htmlBody, p)
			}
			if (textBody == nil || htmlBody == nil) && isInlineMedia(p.Type) {
				*attachments = append(*attachments, p)
			}
		default:
			*attachments = append(*attachments, p)
		}
	}
	if multipartType == "alternative" && textBody != nil && htmlBody != nil {
		// Found HTML only: the text body gets the HTML parts too.
		if textLength == len(*textBody) && htmlLength != len(*htmlBody) {
			*textBody = append(*textBody, (*htmlBody)[htmlLength:]...)
		}
		// Found text only: the HTML body gets the text parts too.
		if htmlLength == len(*htmlBody) && textLength != len(*textBody) {
			*htmlBody = append(*htmlBody, (*textBody)[textLength:]...)
		}
	}
}

// decodeTransfer takes the transfer encoding off a part's content.
func decodeTransfer(encoding string, r io.Reader) io.Reader {
	switch encoding {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &base64Filter{r: bufio.NewReader(r)})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// base64Filter passes on only the characters of the base64 alphabet, so
// that line breaks and stray spaces do not stop the decoder, and stops at
// the end of the padding, so that whatever follows it does not either.
// Padding that is missing at the end is supplied. A failure to read is
// passed on, and is not taken for the end: what was read until then is
// part of the content only.
type base64Filter struct {
	r      *bufio.Reader
	padded bool
	done   bool
	err    error  // the failure that ended reading, other than the end
	count  int    // characters passed on
	tail   []byte // padding still to pass on
}

func (f *base64Filter) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) && !f.done {
		c, err := f.r.ReadByte()
		if err != nil {
			f.done = true
			if !errors.Is(err, io.EOF) {
				f.err = err
				break
			}
			if !f.padded && f.count%4 >= 2 {
				f.tail = []byte("==")[:4-f.count%4]
			}
			break
		}
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
			if f.padded {
				f.done = true
				continue
			}
			p[n] = c
			n++
			f.count++
		case c == '=':
			f.padded = true
			p[n] = c
			n++
			f.count++
		}
	}
	for n < len(p) && len(f.tail) > 0 {
		p[n] = f.tail[0]
		f.tail = f.tail[1:]
		n++
	}
	if n == 0 && f.done {
		if f.err != nil {
			return 0, f.err
		}
		return 0, io.EOF
	}
	return n, nil
}

// textValue decodes a text part's content into UTF-8: transfer encoding,
// then character set, cut to at most max bytes if max is above zero, on a
// character boundary. problem reports content that is not what its header
// says it is. cut says that content is only the start of the part, and may
// end within an escape or a character, which is no fault of the part.
func textValue(p *part, content []byte, max int, cut bool) (value string, problem, truncated bool) {
	if cut {
		content = wholeEscapes(p.Encoding, content)
	}
	decoded, err := io.ReadAll(decodeTransfer(p.Encoding, strings.NewReader(string(content))))
	if err != nil {
		problem = true // keep what was decoded before the damage
	}
	value, bad := charset.Decode(p.charset(), decoded)
	// A character takes at most four bytes in any character set read
	// here, so if only the cut is in the way, the text reads cleanly
	// without at most its last three bytes.
	for i := 1; cut && bad && i <= 3 && i <= len(decoded); i++ {
		if v, b := charset.Decode(p.charset(), decoded[:len(decoded)-i]); !b {
			value, bad = v, false
		}
	}
	problem = problem || bad
	truncated = cut
	if max > 0 && len(value) > max {
		value = value[:max]
		for !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
		truncated = true
	}
	return value, problem, truncated
}

// wholeEscapes takes off the end of content that has been cut short what
// is left of an escape the cut went through: a quoted-printable "=" without
// both its digits, or a lone base64 character, which makes no byte.
func wholeEscapes(encoding string, content []byte) []byte {
	switch encoding {
	case "quoted-printable":
		if i := bytes.LastIndexByte(content, '='); i >= 0 && i >= len(content)-2 {
			return content[:i]
		}
	case "base64":
		// Whatever follows padding is not read, so it does no harm to
		// count it as well.
		n, last := 0, -1
		for i, c := range content {
			switch {
			case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
				n, last = n+1, i
			}
		}
		if n%4 == 1 {
			return content[:last]
		}
	}
	return content
}

// previewLength is how much text a preview holds (RFC 8621: up to 256
// characters).
const previewLength = 256

var (
	hiddenHTML = regexp.MustCompile(`(?is)<(head|style|script|title)\b.*?</(head|style|script|title)\s*>`)
	htmlTag    = regexp.MustCompile(`(?s)<[^>]*>`)
	whitespace = regexp.MustCompile(`\s+`)
)

// preview makes the short plain text a client shows in a list of messages.
func preview(text string, isHTML bool) string {
	text = plainText(text, isHTML)
	if utf8.RuneCountInString(text) > previewLength {
		runes := []rune(text)
		text = string(runes[:previewLength])
	}
	return text
}

// plainText turns a text or HTML part into one line of plain text, without
// what HTML hides and with every run of white space a single space.
func plainText(text string, isHTML bool) string {
	if isHTML {
		text = hiddenHTML.ReplaceAllString(text, " ")
		text = htmlTag.ReplaceAllString(text, " ")
		text = html.UnescapeString(text)
	}
	return strings.TrimSpace(whitespace.ReplaceAllString(text, " "))
}

// contentDisposition is the header that makes a download save under a name.
func contentDisposition(name string) string {
	if name == "" {
		return "attachment"
	}
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": name}); v != "" {
		return v
	}
	return "attachment"
}
