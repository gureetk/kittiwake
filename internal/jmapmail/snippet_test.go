package jmapmail

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSearchSnippets(t *testing.T) {
	f := newFixture(t)
	plain, news := f.id("plain"), f.id("alternative")
	snippets := func(filter any, ids ...string) map[string]map[string]any {
		t.Helper()
		name, out := f.call("SearchSnippet/get", map[string]any{"filter": filter, "emailIds": ids})
		if name != "SearchSnippet/get" {
			t.Fatalf("answered %s: %v", name, out)
		}
		got := map[string]map[string]any{}
		for _, raw := range out["list"].([]any) {
			s := raw.(map[string]any)
			got[s["emailId"].(string)] = s
		}
		return got
	}

	got := snippets(map[string]any{"text": "CAFÉ"}, plain, news)
	if s := got[plain]; s["subject"] != "<mark>Café</mark> on Friday" || s["preview"] != "Shall we meet at the <mark>café</mark>? See you." {
		t.Errorf("plain: %v", s)
	}
	if s := got[news]; s["subject"] != nil || s["preview"] != nil {
		t.Errorf("no match: %v", s)
	}

	got = snippets(map[string]any{"operator": "AND", "conditions": []any{
		map[string]any{"body": "news"}, map[string]any{"from": "news@example.org"},
	}}, news)
	if s := got[news]; s["subject"] != nil || s["preview"] != "Plain <mark>news</mark> — with a dash." {
		t.Errorf("body only: %v", s)
	}

	got = snippets(map[string]any{"operator": "NOT", "conditions": []any{map[string]any{"text": "café"}}}, plain)
	if s := got[plain]; s["subject"] != nil || s["preview"] != nil {
		t.Errorf("under NOT: %v", s)
	}
	got = snippets(nil, plain)
	if s := got[plain]; s["subject"] != nil || s["preview"] != nil {
		t.Errorf("no filter: %v", s)
	}

	_, out := f.call("SearchSnippet/get", map[string]any{"filter": map[string]any{"text": "x"}, "emailIds": []string{plain, "e-nope", plain}})
	if len(out["list"].([]any)) != 1 || asJSON(out["notFound"]) != `["e-nope"]` {
		t.Errorf("answer %v", out)
	}
	for want, args := range map[string]map[string]any{
		"invalidArguments": {"filter": map[string]any{"text": "x"}},
		"requestTooLarge":  {"emailIds": make([]string, 1001)},
	} {
		if name, out := f.call("SearchSnippet/get", args); name != "error" || out["type"] != want {
			t.Errorf("%s: %s %v", want, name, out)
		}
	}
}

func TestMarking(t *testing.T) {
	if got, ok := markAll("Tom & <Jerry> & tom", []string{"TOM", "jerry"}); !ok || got != "<mark>Tom</mark> &amp; &lt;<mark>Jerry</mark>&gt; &amp; <mark>tom</mark>" {
		t.Errorf("markAll: %q", got)
	}
	if got, ok := markAll("new newsletter", []string{"new", "news"}); !ok || got != "<mark>new</mark> <mark>news</mark>letter" {
		t.Errorf("the longer term at the same place: %q", got)
	}
	if _, ok := markAll("nothing here", []string{"else"}); ok {
		t.Error("a match in nothing")
	}

	long := strings.Repeat("filler words go here ", 30) + "the needle is here " + strings.Repeat("and more text after ", 30)
	got, ok := excerpt(long, []string{"needle"})
	if !ok || len(got) > maxSnippet || !strings.Contains(got, "<mark>needle</mark>") || !strings.HasPrefix(got, strings.Fields(got)[0]) {
		t.Errorf("excerpt %q (%d octets)", got, len(got))
	}
	if i := strings.Index(got, "<mark>"); i > snippetLead {
		t.Errorf("%d octets before the match", i)
	}
	if strings.HasPrefix(got, "iller") || strings.HasPrefix(got, "ords") {
		t.Errorf("starts inside a word: %q", got)
	}

	// Escapes and wide characters count in octets, and nothing is cut in
	// the middle of a character.
	wide := strings.Repeat("日本語&", 60) + "針" + strings.Repeat("<日本語>", 60)
	got, ok = excerpt(wide, []string{"針"})
	if !ok || len(got) > maxSnippet || !utf8.ValidString(got) || !strings.Contains(got, "<mark>針</mark>") {
		t.Errorf("wide %q (%d octets)", got, len(got))
	}
	// A match long enough that it and the usual text before it do not fit
	// together is shown, with less before it.
	term := strings.Repeat("z", maxSnippet-len("<mark></mark>")-snippetLead/2)
	got, ok = excerpt(strings.Repeat("word ", 40)+term+" and after", []string{term})
	if !ok || len(got) > maxSnippet || !strings.Contains(got, "<mark>"+term+"</mark>") {
		t.Errorf("a long match: %q (%d octets)", got, len(got))
	}
	if _, ok := excerpt("short", []string{strings.Repeat("x", 300)}); ok {
		t.Error("a term longer than a preview")
	}
	if _, ok := excerpt(strings.Repeat("y", 300), []string{strings.Repeat("y", 300)}); ok {
		t.Error("a match longer than a preview")
	}
}
