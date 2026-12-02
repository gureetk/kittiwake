package jmapmail

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestAddresses(t *testing.T) {
	tests := []struct{ in, want string }{
		{`Alice <alice@example.org>`, `[{"name":"Alice","email":"alice@example.org"}]`},
		{`"Smith, Al" <al@example.org>, bob@example.org`, `[{"name":"Smith, Al","email":"al@example.org"},{"name":null,"email":"bob@example.org"}]`},
		{`=?utf-8?q?Gr=C3=BC=C3=9Fe?= <g@example.org>`, `[{"name":"Grüße","email":"g@example.org"}]`},
		{`John Q. Public <jqp@example.org>`, `[{"name":"John Q. Public","email":"jqp@example.org"}]`},
		{`Broken [name] <x@example.org>`, `[{"name":"Broken [name]","email":"x@example.org"}]`},
		{`undisclosed-recipients:;`, `[]`},
		{"Alice\r\n <alice@example.org>", `[{"name":"Alice","email":"alice@example.org"}]`},
		{`not an address`, `[]`},
		{``, `[]`},
	}
	for _, tt := range tests {
		if got := asJSON(asAddresses(tt.in)); got != tt.want {
			t.Errorf("%q: %s, want %s", tt.in, got, tt.want)
		}
	}
	got := asJSON(asGroupedAddresses(`a@example.org, Team: b@example.org, "C" <c@example.org>;, d@example.org`))
	want := `[{"name":null,"addresses":[{"name":null,"email":"a@example.org"}]},{"name":"Team","addresses":[{"name":null,"email":"b@example.org"},{"name":"C","email":"c@example.org"}]},{"name":null,"addresses":[{"name":null,"email":"d@example.org"}]}]`
	if got != want {
		t.Errorf("groups:\n%s\nwant\n%s", got, want)
	}
}

func TestHeaderForms(t *testing.T) {
	if got := asText(" =?iso-8859-1?q?Caf=E9?=\r\n  ok "); got != "Café  ok" {
		t.Errorf("text %q", got)
	}
	if got := asText(" =?x-unheard-of?q?abc?="); got != "=?x-unheard-of?q?abc?=" {
		t.Errorf("unreadable word %q", got)
	}
	if got := asMessageIDs(" <a@x> <b@x>\r\n\t<c@x>"); !slices.Equal(got, []string{"a@x", "b@x", "c@x"}) {
		t.Errorf("message ids %q", got)
	}
	if got := asMessageIDs(" none"); got != nil {
		t.Errorf("no ids %q", got)
	}
	for in, want := range map[string]string{
		" Tue, 3 Nov 2026 10:00:00 +0100 (CET)": "2026-11-03T10:00:00+01:00",
		" 3 Nov 2026 10:00 -0500":               "2026-11-03T10:00:00-05:00",
	} {
		if got := asDate(in); got == nil || *got != want {
			t.Errorf("date %q: %v, want %s", in, got, want)
		}
	}
	if got := asDate(" yesterday"); got != nil {
		t.Errorf("an unreadable date gave %s", *got)
	}

	for p, ok := range map[string]bool{
		"header:Subject": true, "header:Subject:asText": true, "header:Subject:all": true, "header:Subject:asText:all": true,
		"header:": false, "header:Subject:asNope": false, "header:Subject:all:asText": false, "header:Subject:all:all": false,
		"header:A B": false, "subject": false,
	} {
		if _, got := parseHeaderProperty(p); got != ok {
			t.Errorf("%s: %v", p, got)
		}
	}

	fields := parseHeader([]byte("Received: one\r\nReceived: two\r\n folded\r\nX: y\r\n\r\nBody: not a field\r\n"))
	h, _ := parseHeaderProperty("header:Received:all")
	if got := asJSON(h.value(fields)); got != `[" one"," two\r\n folded"]` {
		t.Errorf("all %s", got)
	}
	h, _ = parseHeaderProperty("header:received:asText")
	if got := h.value(fields); got != "two folded" {
		t.Errorf("last %v", got)
	}
	if h, _ := parseHeaderProperty("header:Body"); h.value(fields) != nil {
		t.Error("a field after the header was read")
	}
}

func leaf(section, typ string, opts ...func(*part)) *part {
	p := &part{Section: section, Type: typ}
	for _, o := range opts {
		o(p)
	}
	return p
}

func multi(typ string, sub ...*part) *part { return &part{Type: "multipart/" + typ, Sub: sub} }

func attached(p *part) { p.Disposition = "attachment" }
func named(p *part)    { p.DispParams = map[string]string{"filename": "f.txt"} }

func sections(parts []*part) []string {
	var s []string
	for _, p := range parts {
		s = append(s, p.Section)
	}
	return s
}

// The cases follow RFC 8621, section 4.1.4.
func TestBodies(t *testing.T) {
	tests := []struct {
		name                    string
		root                    *part
		text, html, attachments []string
	}{
		{"plain", leaf("1", "text/plain"), []string{"1"}, []string{"1"}, nil},
		{"alternative", multi("alternative", leaf("1", "text/plain"), leaf("2", "text/html")), []string{"1"}, []string{"2"}, nil},
		{"html only in an alternative", multi("alternative", leaf("1", "text/html")), []string{"1"}, []string{"1"}, nil},
		{"mixed with an attachment", multi("mixed", leaf("1", "text/plain"), leaf("2", "image/png", attached)), []string{"1"}, []string{"1"}, []string{"2"}},
		{"a named text part after the first", multi("mixed", leaf("1", "text/plain"), leaf("2", "text/plain", named)), []string{"1"}, []string{"1"}, []string{"2"}},
		{"inline image in mixed", multi("mixed", leaf("1", "text/plain"), leaf("2", "image/jpeg"), leaf("3", "text/plain")),
			[]string{"1", "2", "3"}, []string{"1", "2", "3"}, nil},
		{"related", multi("related", leaf("1", "text/html"), leaf("2", "image/gif")), []string{"1"}, []string{"1"}, []string{"2"}},
		{"alternative with related", multi("alternative", leaf("1", "text/plain"), multi("related", leaf("2.1", "text/html"), leaf("2.2", "image/gif"))),
			[]string{"1"}, []string{"2.1"}, []string{"2.2"}},
		{"the RFC's example", multi("mixed",
			leaf("1", "text/plain"),
			multi("alternative",
				multi("mixed", leaf("2.1.1", "text/plain"), leaf("2.1.2", "image/jpeg")),
				multi("mixed", leaf("2.2.1", "text/html"), leaf("2.2.2", "image/jpeg"))),
			leaf("3", "image/jpeg", attached),
			leaf("4", "application/x-excel"),
			leaf("5", "message/rfc822"),
		), []string{"1", "2.1.1", "2.1.2"}, []string{"1", "2.2.1", "2.2.2"}, []string{"2.1.2", "2.2.2", "3", "4", "5"}},
	}
	for _, tt := range tests {
		text, html, att := bodies(tt.root)
		if got := sections(text); !slices.Equal(got, tt.text) {
			t.Errorf("%s: text %v, want %v", tt.name, got, tt.text)
		}
		if got := sections(html); !slices.Equal(got, tt.html) {
			t.Errorf("%s: html %v, want %v", tt.name, got, tt.html)
		}
		if got := sections(att); !slices.Equal(got, tt.attachments) {
			t.Errorf("%s: attachments %v, want %v", tt.name, got, tt.attachments)
		}
	}
}

func TestBlobIDs(t *testing.T) {
	for _, tt := range []struct{ id, section string }{{"eabc", ""}, {"eabc", "1"}, {"eabc", "2.10.3"}} {
		blob := messageBlob(tt.id)
		if tt.section != "" {
			blob = partBlob(tt.id, tt.section)
		}
		if strings.ContainsAny(blob, ".") {
			t.Errorf("%s is not a valid JMAP id", blob)
		}
		id, section, ok := parseBlob(blob)
		if !ok || id != tt.id || section != tt.section {
			t.Errorf("%s: %q %q %v", blob, id, section, ok)
		}
	}
	for _, bad := range []string{"", "M", "X1", "Peabc", "Peabc_", "Peabc_0", "Peabc_1--2", "P_1", "Peabc_a"} {
		if _, _, ok := parseBlob(bad); ok {
			t.Errorf("%q was read as a blob", bad)
		}
	}
}

func TestDecodeTransfer(t *testing.T) {
	tests := []struct{ enc, in, want string }{
		{"base64", "aGVs\r\nbG8=\r\n", "hello"},
		{"base64", "aGVsbG8=\r\n--boundary-ish trailer", "hello"},
		{"base64", " aGVs bG8 ", "hello"},
		{"quoted-printable", "caf=C3=A9=\r\n!", "café!"},
		{"7bit", "as is", "as is"},
		{"", "as is", "as is"},
	}
	for _, tt := range tests {
		got, err := io.ReadAll(decodeTransfer(tt.enc, strings.NewReader(tt.in)))
		if err != nil || string(got) != tt.want {
			t.Errorf("%s %q: %q, %v", tt.enc, tt.in, got, err)
		}
	}
}

// A source that fails partway gives an error, whatever the encoding, and
// not the end of a content cut short.
func TestDecodingPassesOnAFailure(t *testing.T) {
	failure := errors.New("connection reset")
	for _, tt := range []struct{ enc, in string }{
		{"base64", "aGVs"},
		{"base64", "aGVsbG8gd2"},
		{"quoted-printable", "caf=C3=A9"},
		{"", "as is"},
	} {
		src := io.MultiReader(strings.NewReader(tt.in), iotest.ErrReader(failure))
		got, err := io.ReadAll(decodeTransfer(tt.enc, src))
		if !errors.Is(err, failure) {
			t.Errorf("%s %q: %q, %v", tt.enc, tt.in, got, err)
		}
	}
}

func TestPreview(t *testing.T) {
	html := "<html><head><title>T</title><style>p { color: red }</style></head><body><p>Hi&nbsp;there &amp; <b>you</b></p><script>x()</script></body></html>"
	if got := preview(html, true); got != "Hi\u00a0there & you" {
		t.Errorf("html preview %q", got)
	}
	long := strings.Repeat("é ", 300)
	if got := preview(long, false); len([]rune(got)) != previewLength {
		t.Errorf("preview of %d characters", len([]rune(got)))
	}
}

// Text fetched only in part may end within a character or an escape. That
// is the cut's doing, not the message's, and is not reported as a problem;
// what is left of the character is left out.
func TestACutIsNotAnEncodingProblem(t *testing.T) {
	cafe := "café, then more"
	upTo := func(s, end string) string { return s[:strings.Index(s, end)+len(end)] }
	tests := []struct {
		name, encoding, charset, content, want string
	}{
		{"within a character", "8bit", "utf-8", cafe[:4], "caf"},
		{"within a character, said to be ASCII", "8bit", "", cafe[:4], "caf"},
		{"within the first character", "8bit", "utf-8", "é"[:1], ""},
		{"within a character of four bytes", "8bit", "utf-8", ("caf" + string(rune(0x1F600)))[:6], "caf"},
		{"within an escape", "quoted-printable", "utf-8", upTo("caf=C3=A9, then", "=A"), "caf"},
		{"after the = of an escape", "quoted-printable", "utf-8", upTo("caf=C3=A9, then", "=C3="), "caf"},
		{"within a soft line break", "quoted-printable", "utf-8", "caf=C3=A9 and=\r", "café and"},
		{"after a lone base64 character", "base64", "utf-8", "Y2Fmw6ksIHRoZW4gbW9yZQ"[:5], "caf"},
		{"within a character from base64", "base64", "utf-8", "Y2Fmw6ksIHRoZW4gbW9yZQ"[:6], "caf"},
		{"within a character of UTF-16", "binary", "utf-16be", string([]byte{0, 'c', 0, 'a', 0, 'f', 0}), "caf"},
	}
	for _, tt := range tests {
		p := &part{Type: "text/plain", Encoding: tt.encoding, Params: map[string]string{}}
		if tt.charset != "" {
			p.Params["charset"] = tt.charset
		}
		value, problem, truncated := textValue(p, []byte(tt.content), 0, true)
		if value != tt.want || problem || !truncated {
			t.Errorf("%s: %q, problem %v, truncated %v; want %q", tt.name, value, problem, truncated, tt.want)
		}
		// The same content, whole, is damaged.
		if tt.name != "within a soft line break" {
			if _, problem, _ := textValue(p, []byte(tt.content), 0, false); !problem {
				t.Errorf("%s: not cut, it is no problem", tt.name)
			}
		}
	}
	// Damage before the cut is still damage.
	p := &part{Type: "text/plain", Encoding: "8bit", Params: map[string]string{"charset": "utf-8"}}
	if _, problem, _ := textValue(p, []byte(cafe[:4]+cafe[5:]+cafe[:4]), 0, true); !problem {
		t.Error("a broken character before the cut is no problem")
	}
}
