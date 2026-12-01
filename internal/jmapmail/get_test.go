package jmapmail

import (
	"context"
	"testing"

	"github.com/gureetk/kittiwake/internal/imapread"
)

// A /get names each id it was asked for once: in the list if there is such
// an object, in notFound if not, however often it was asked for.
func TestAGetAnswersEachIDOnce(t *testing.T) {
	f, submission, _ := newFilterFixture(t)
	_, out := f.quotaCall("Quota/get", map[string]any{"ids": nil})
	quota := out["list"].([]any)[1].(map[string]any)["id"].(string)
	for method, id := range map[string]string{
		"Identity/get":        f.identity("user@example.org"),
		"Mailbox/get":         f.mailbox("INBOX"),
		"Quota/get":           quota,
		"EmailSubmission/get": submission,
	} {
		args := map[string]any{"ids": []string{"x-nope", id, "x-nope", id}, "properties": []string{"id"}}
		var out map[string]any
		if method == "Quota/get" {
			_, out = f.quotaCall(method, args)
		} else {
			_, out = f.call(method, args)
		}
		if asJSON(out["list"]) != `[{"id":"`+id+`"}]` || asJSON(out["notFound"]) != `["x-nope"]` {
			t.Errorf("%s: %v", method, out)
		}
	}
}

// A server may name the same quota twice; by id, as in the whole list, the
// first is the one given.
func TestAQuotaNamedTwiceIsAnsweredAsFirstNamed(t *testing.T) {
	f := newFixture(t)
	f.src.Quotas = func(context.Context) ([]imapread.Quota, error) {
		return []imapread.Quota{
			{Root: "User quota", Resource: "MESSAGE", Usage: 42, Limit: 1000},
			{Root: "User quota", Resource: "MESSAGE", Usage: 43, Limit: 1000},
		}, nil
	}
	_, out := f.quotaCall("Quota/get", map[string]any{"ids": nil, "properties": []string{"used"}})
	first := out["list"].([]any)[0].(map[string]any)
	if first["used"] != float64(42) {
		t.Fatalf("the whole list: %v", out)
	}
	_, out = f.quotaCall("Quota/get", map[string]any{"ids": []string{first["id"].(string)}, "properties": []string{"used"}})
	if asJSON(out["list"]) != asJSON([]any{first}) {
		t.Errorf("by id: %v", out)
	}
}
