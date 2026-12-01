package jmapmail

import (
	"context"
	"slices"
	"testing"

	"github.com/gureetk/kittiwake/internal/imapread"
)

// newFilterFixture is a fixture with two quotas and one submission, so
// that every query that filters has something to find.
func newFilterFixture(t *testing.T) (f *fixture, submission, email string) {
	t.Helper()
	f = newSendingFixture(t)
	f.src.Quotas = func(context.Context) ([]imapread.Quota, error) {
		return []imapread.Quota{
			{Root: "User quota", Resource: "STORAGE", Usage: 2048, Limit: 10240},
			{Root: "User quota", Resource: "MESSAGE", Usage: 42, Limit: 1000},
		}, nil
	}
	_, out := f.call("Email/set", map[string]any{"create": map[string]any{"d": draft(f.drafts(), "user@example.org", "friend@example.net")}})
	email = out["created"].(map[string]any)["d"].(map[string]any)["id"].(string)
	if refused := f.submit(map[string]any{"identityId": f.identity("user@example.org"), "emailId": email}); refused != nil {
		t.Fatalf("submission refused: %v", refused)
	}
	_, out = f.call("EmailSubmission/get", map[string]any{"ids": nil})
	submission = out["list"].([]any)[0].(map[string]any)["id"].(string)
	return f, submission, email
}

// filtered calls a method that takes a filter, with that filter.
func (f *fixture) filtered(method string, filter any) (string, map[string]any) {
	f.t.Helper()
	switch method {
	case "Quota/query":
		return f.quotaCall(method, map[string]any{"filter": filter})
	case "SearchSnippet/get":
		return f.call(method, map[string]any{"filter": filter, "emailIds": []string{}})
	}
	return f.call(method, map[string]any{"filter": filter})
}

// filterQuery runs a query with a filter and returns the ids it found, or
// the type of the error it answered with.
func (f *fixture) filterQuery(method string, filter any) ([]string, string) {
	f.t.Helper()
	name, out := f.filtered(method, filter)
	if name == "error" {
		return nil, errorType(name, out)
	}
	return asStrings(out["ids"]), ""
}

func TestFiltersJoinTheirConditions(t *testing.T) {
	f, submission, email := newFilterFixture(t)
	inbox, sent := f.mailbox("INBOX"), f.mailbox("Sent")
	_, out := f.quotaCall("Quota/get", map[string]any{"ids": nil})
	storage := out["list"].([]any)[0].(map[string]any)["id"].(string)
	count := out["list"].([]any)[1].(map[string]any)["id"].(string)

	and := func(c ...any) any { return map[string]any{"operator": "AND", "conditions": c} }
	or := func(c ...any) any { return map[string]any{"operator": "OR", "conditions": c} }
	not := func(c ...any) any { return map[string]any{"operator": "NOT", "conditions": c} }
	ofEmail := map[string]any{"emailIds": []string{email}}
	noIdentity := map[string]any{"identityIds": []string{"nope"}}
	for _, tc := range []struct {
		method string
		filter any
		want   []string
	}{
		{"Mailbox/query", and(map[string]any{"hasAnyRole": true}, map[string]any{"role": "inbox"}), []string{inbox}},
		{"Mailbox/query", or(map[string]any{"role": "inbox"}, map[string]any{"role": "sent"}), []string{inbox, sent}},
		{"Mailbox/query", and(not(map[string]any{"role": "inbox"}), map[string]any{"role": "sent"}), []string{sent}},
		{"Mailbox/query", not(nil), []string{}},
		{"Quota/query", and(map[string]any{"name": "user"}, map[string]any{"resourceType": "count"}), []string{count}},
		{"Quota/query", or(map[string]any{"resourceType": "count"}, map[string]any{"resourceType": "octets"}), []string{storage, count}},
		{"Quota/query", map[string]any{"name": "user", "resourceType": "count"}, []string{count}},
		{"Quota/query", not(map[string]any{"resourceType": "count"}), []string{storage}},
		{"EmailSubmission/query", and(ofEmail, noIdentity), []string{}},
		{"EmailSubmission/query", or(noIdentity, ofEmail), []string{submission}},
		{"EmailSubmission/query", map[string]any{"emailIds": []string{email}, "identityIds": []string{"nope"}}, []string{}},
		{"EmailSubmission/query", not(noIdentity), []string{submission}},
	} {
		got, failed := f.filterQuery(tc.method, tc.filter)
		if failed != "" || !slices.Equal(got, tc.want) {
			t.Errorf("%s %s: %v %s, want %v", tc.method, asJSON(tc.filter), got, failed, tc.want)
		}
	}
}

// nested wraps a condition in depth operators of one condition each.
func nested(depth int, condition any) any {
	for range depth {
		condition = map[string]any{"operator": "AND", "conditions": []any{condition}}
	}
	return condition
}

func TestFiltersNestSixteenDeepAndNoFurther(t *testing.T) {
	f, submission, _ := newFilterFixture(t)
	plain := f.id("plain")
	for method, tc := range map[string]struct {
		condition any
		want      []string
	}{
		"Mailbox/query":         {map[string]any{"role": "inbox"}, []string{f.mailbox("INBOX")}},
		"Quota/query":           {map[string]any{"resourceType": "nope"}, []string{}},
		"EmailSubmission/query": {map[string]any{"undoStatus": "final"}, []string{submission}},
		"Email/query":           {map[string]any{"inMailbox": ""}, []string{}},
	} {
		if got, failed := f.filterQuery(method, nested(maxFilterDepth, tc.condition)); failed != "" || !slices.Equal(got, tc.want) {
			t.Errorf("%s, %d deep: %v %s, want %v", method, maxFilterDepth, got, failed, tc.want)
		}
		if _, failed := f.filterQuery(method, nested(maxFilterDepth+1, tc.condition)); failed != "unsupportedFilter" {
			t.Errorf("%s, %d deep: answered %q", method, maxFilterDepth+1, failed)
		}
	}

	snippet := func(filter any) (string, map[string]any) {
		return f.call("SearchSnippet/get", map[string]any{"filter": filter, "emailIds": []string{plain}})
	}
	name, out := snippet(nested(maxFilterDepth, map[string]any{"subject": "café"}))
	if name != "SearchSnippet/get" || out["list"].([]any)[0].(map[string]any)["subject"] != "<mark>Café</mark> on Friday" {
		t.Errorf("SearchSnippet/get, %d deep: %s %v", maxFilterDepth, name, out)
	}
	if name, out := snippet(nested(maxFilterDepth+1, map[string]any{"subject": "café"})); errorType(name, out) != "unsupportedFilter" {
		t.Errorf("SearchSnippet/get, %d deep: %s %v", maxFilterDepth+1, name, out)
	}
}

func TestFiltersThatCannotBeReadAreRefused(t *testing.T) {
	f, _, _ := newFilterFixture(t)
	for _, tc := range []struct {
		filter        any
		want, snippet string
	}{
		{[]any{}, "invalidArguments", "invalidArguments"},
		{map[string]any{"operator": "AND"}, "invalidArguments", "invalidArguments"},
		{map[string]any{"operator": 1, "conditions": []any{}}, "invalidArguments", "invalidArguments"},
		{map[string]any{"operator": "AND", "conditions": []any{"role"}}, "invalidArguments", "invalidArguments"},
		// A snippet takes its terms from under any operator.
		{map[string]any{"operator": "XOR", "conditions": []any{}}, "unsupportedFilter", ""},
	} {
		for _, method := range []string{"Mailbox/query", "Quota/query", "EmailSubmission/query", "SearchSnippet/get"} {
			want := tc.want
			if method == "SearchSnippet/get" {
				want = tc.snippet
			}
			if name, out := f.filtered(method, tc.filter); errorType(name, out) != want {
				t.Errorf("%s %s: %s %v, want %s", method, asJSON(tc.filter), name, out, want)
			}
		}
	}
}
