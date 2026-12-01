package jmapmail

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
)

func TestPage(t *testing.T) {
	ids := []string{"a", "b", "c", "d", "e"}
	num := func(n int) *int { return &n }
	str := func(s string) *string { return &s }
	for _, tt := range []struct {
		name     string
		position int
		anchor   *string
		offset   int
		limit    *int
		most     int
		start    int
		want     string
	}{
		{"everything", 0, nil, 0, nil, 0, 0, "abcde"},
		{"from a position", 2, nil, 0, nil, 0, 2, "cde"},
		{"a limit", 1, nil, 0, num(2), 0, 1, "bc"},
		{"no room", 1, nil, 0, num(0), 0, 1, ""},
		{"from the end", -2, nil, 0, nil, 0, 3, "de"},
		{"from before the start", -9, nil, 0, nil, 0, 0, "abcde"},
		{"past the end", 9, nil, 0, nil, 0, 5, ""},
		{"the server's most", 0, nil, 0, nil, 3, 0, "abc"},
		{"a limit above the server's most", 1, nil, 0, num(4), 3, 1, "bcd"},
		{"an anchor", 0, str("c"), 0, num(2), 0, 2, "cd"},
		{"before an anchor", 0, str("c"), -1, num(2), 0, 1, "bc"},
		{"far before an anchor", 0, str("c"), -9, num(2), 0, 0, "ab"},
		{"after an anchor", 0, str("c"), 1, nil, 0, 3, "de"},

		// A client may send any number at all.
		{"the largest limit", 2, nil, 0, num(math.MaxInt), 0, 2, "cde"},
		{"the largest limit and most", 2, nil, 0, num(math.MaxInt), 2, 2, "cd"},
		{"the largest position", math.MaxInt, nil, 0, num(math.MaxInt), 0, 5, ""},
		{"the smallest position", math.MinInt, nil, 0, num(math.MaxInt), 0, 0, "abcde"},
		{"the largest offset", 0, str("c"), math.MaxInt, num(math.MaxInt), 0, 5, ""},
		{"the smallest offset", 0, str("c"), math.MinInt, num(math.MaxInt), 0, 0, "abcde"},
	} {
		start, got, err := page(ids, tt.position, tt.anchor, tt.offset, tt.limit, tt.most)
		if err != nil || start != tt.start || strings.Join(got, "") != tt.want {
			t.Errorf("%s: from %d %q, %v; want from %d %q", tt.name, start, got, err, tt.start, tt.want)
		}
	}
	if _, _, err := page(ids, 0, str("z"), 0, nil, 0); jmap.ErrorFor(err).Type != "anchorNotFound" {
		t.Errorf("an anchor that is not there: %v", err)
	}
	if _, _, err := page(ids, 0, nil, 0, num(-1), 0); jmap.ErrorFor(err).Type != "invalidArguments" {
		t.Errorf("a negative limit: %v", err)
	}
	if start, got, err := page(nil, -1, nil, 0, num(3), 0); err != nil || start != 0 || len(got) != 0 {
		t.Errorf("no results: from %d %v, %v", start, got, err)
	}
}

// The limit a page from a position is read with is what page holds to.
func TestPageLimit(t *testing.T) {
	const most = 3
	ids := []string{"a", "b", "c", "d", "e"}
	num := func(n int) *int { return &n }
	for _, limit := range []*int{nil, num(0), num(1), num(most), num(most + 1), num(math.MaxInt)} {
		_, want, _ := page(ids, 0, nil, 0, limit, most)
		if got := pageLimit(limit, most); got != len(want) {
			asked := "none"
			if limit != nil {
				asked = fmt.Sprint(*limit)
			}
			t.Errorf("limit %s: %d, want %d", asked, got, len(want))
		}
	}
}

// Every query pages the same way, and none of them falls over a number a
// client made up.
func TestQueriesTakeAnyLimit(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	f.src.Quotas = func(context.Context) ([]imapread.Quota, error) {
		return []imapread.Quota{{Root: "User quota", Resource: "STORAGE", Usage: 1, Limit: 10}}, nil
	}
	for _, method := range []string{"Email/query", "Mailbox/query", "EmailSubmission/query", "Quota/query"} {
		using := []string{jmap.CapCore, jmap.CapMail, CapSubmission, CapQuota}
		call := func(args map[string]any) (string, map[string]any) {
			args["accountId"] = f.acct
			r := f.requestUsing(using, []any{[]any{method, args, "c"}})
			return r[0][0].(string), r[0][1].(map[string]any)
		}
		name, all := call(map[string]any{})
		if name != method {
			t.Fatalf("%s answered %s: %v", method, name, all)
		}
		ids := all["ids"].([]any)
		for _, args := range []map[string]any{
			{"position": 0, "limit": math.MaxInt64},
			{"position": math.MaxInt64, "limit": math.MaxInt64},
			{"position": math.MinInt64, "limit": math.MaxInt64},
		} {
			name, out := call(args)
			if name != method {
				t.Errorf("%s with %v answered %s: %v", method, args, name, out)
				continue
			}
			want := len(ids)
			if args["position"] == math.MaxInt64 {
				want = 0
			}
			if got := out["ids"].([]any); len(got) != want {
				t.Errorf("%s with %v: %d ids, want %d", method, args, len(got), want)
			}
		}
		if name, out := call(map[string]any{"limit": -1}); name != "error" || out["type"] != "invalidArguments" {
			t.Errorf("%s with a negative limit: %s %v", method, name, out)
		}
		if len(ids) > 0 {
			name, out := call(map[string]any{"anchor": ids[0], "anchorOffset": math.MaxInt64, "limit": math.MaxInt64})
			if name != method || len(out["ids"].([]any)) != 0 {
				t.Errorf("%s from far past an anchor: %s %v", method, name, out)
			}
		}
	}
}

// A header field given raw may be folded (RFC 8621, 4.1.2.1), and its name
// has to be one a message can carry.
func TestCreateWithAFoldedHeader(t *testing.T) {
	f := newWritableFixture(t, imap.CapUIDPlus)
	email := func(header, value string) map[string]any {
		return map[string]any{
			"mailboxIds": map[string]bool{f.mailbox("Projects/Garden"): true},
			"subject":    "Folded",
			header:       value,
		}
	}
	created := f.create(email("header:X-Long", " the first line,\r\n the second line\r\n\tand the third"))
	raw := f.raw(created["id"].(string))
	var field string
	for _, line := range strings.SplitAfter(raw, "\r\n") {
		if strings.HasPrefix(strings.ToLower(line), "x-long:") || field != "" && (line[0] == ' ' || line[0] == '\t') {
			field += line
		} else if field != "" {
			break
		}
	}
	if got := strings.Join(strings.Fields(field), " "); got != "X-Long: the first line, the second line and the third" {
		t.Errorf("the field reads %q in the message:\n%s", field, raw)
	}

	before, appended := f.emailState(), len(f.imap.Commands())
	for _, name := range []string{"header:X Spaced", "header:X-Tab\there", "header:X-Ünïcode", "header:X-Ctl\x01"} {
		out := f.set(map[string]any{"create": map[string]any{"k1": email(name, "value")}})
		if e := setErr(out, "notCreated", "k1"); e["type"] != "invalidProperties" || !slices.Contains(asStrings(e["properties"]), name) {
			t.Errorf("%q: %v", name, out)
		}
	}
	if f.emailState() != before || slices.Contains(f.imap.Commands()[appended:], "APPEND") {
		t.Error("a refused creation changed something")
	}
}

func asStrings(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		s, _ := item.(string)
		out = append(out, s)
	}
	return out
}

// Email/query reads only the page asked for when it can, and the whole
// list when it needs it, for an anchor or a position from the end: either
// way, each page and total is what paging the whole list gives.
func TestEmailQueryPagesAgreeWithTheWholeList(t *testing.T) {
	f := newFixture(t)
	num := func(n int) *int { return &n }
	for _, collapse := range []bool{false, true} {
		base := map[string]any{"sort": []map[string]any{{"property": "receivedAt", "isAscending": false}}, "collapseThreads": collapse}
		_, all := f.call("Email/query", maps.Clone(base))
		full := asStrings(all["ids"])
		if len(full) < 4 {
			t.Fatalf("collapsed %v: %d messages", collapse, len(full))
		}
		type ask struct {
			position int
			anchor   *string
			offset   int
		}
		var asks []ask
		for position := -len(full) - 2; position <= len(full)+2; position++ {
			asks = append(asks, ask{position: position})
		}
		for i := range full {
			for _, offset := range []int{-2, 0, 1} {
				asks = append(asks, ask{anchor: &full[i], offset: offset})
			}
		}
		for _, a := range asks {
			for _, limit := range []*int{nil, num(0), num(1), num(2), num(maxQueryLimit + 1)} {
				for _, total := range []bool{false, true} {
					args := maps.Clone(base)
					args["position"], args["calculateTotal"] = a.position, total
					if a.anchor != nil {
						args["anchor"], args["anchorOffset"] = *a.anchor, a.offset
					}
					if limit != nil {
						args["limit"] = *limit
					}
					name, out := f.call("Email/query", args)
					start, want, err := page(full, a.position, a.anchor, a.offset, limit, maxQueryLimit)
					if name != "Email/query" || err != nil {
						t.Fatalf("%v: %s %v, %v", args, name, out, err)
					}
					wantTotal, wantLimit := any(nil), any(nil)
					if total {
						wantTotal = float64(len(full))
					}
					if limit == nil || *limit > maxQueryLimit {
						wantLimit = float64(maxQueryLimit)
					}
					if got := asStrings(out["ids"]); !slices.Equal(got, want) || out["position"] != float64(start) ||
						out["total"] != wantTotal || out["limit"] != wantLimit || out["queryState"] != all["queryState"] {
						t.Errorf("%v: %v; want from %d %v, total %v, limit %v", args, out, start, want, wantTotal, wantLimit)
					}
				}
			}
		}
	}
}
