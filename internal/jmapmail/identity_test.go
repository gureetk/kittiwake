package jmapmail

import (
	"testing"
)

func TestMayUse(t *testing.T) {
	addresses := []string{"me@example.org", "*@example.net"}
	for email, want := range map[string]bool{
		"me@example.org":      true,
		"ME@Example.ORG":      true,
		"you@example.org":     false,
		"anyone@example.net":  true,
		"anyone@EXAMPLE.NET":  true,
		"*@example.net":       true,
		"me@sub.example.net":  false,
		"me@example.net.evil": false,
		"example.net":         false,
		"@example.net":        false,
	} {
		if got := MayUse(addresses, email); got != want {
			t.Errorf("%q: %v", email, got)
		}
	}
}

// identities returns the account's identities by address.
func (f *fixture) identities() map[string]map[string]any {
	f.t.Helper()
	_, out := f.call("Identity/get", map[string]any{"ids": nil})
	got := map[string]map[string]any{}
	for _, raw := range out["list"].([]any) {
		id := raw.(map[string]any)
		got[id["email"].(string)] = id
	}
	return got
}

func TestIdentityGet(t *testing.T) {
	f := newFixture(t)
	ids := f.identities()
	me, wild := ids["user@example.org"], ids["*@example.net"]
	if len(ids) != 2 || me == nil || wild == nil {
		t.Fatalf("identities %v", ids)
	}
	if asJSON(me) != `{"bcc":null,"email":"user@example.org","htmlSignature":"","id":"`+me["id"].(string)+`","mayDelete":false,"name":"User","replyTo":null,"textSignature":""}` {
		t.Errorf("identity %s", asJSON(me))
	}
	_, out := f.call("Identity/get", map[string]any{"ids": []string{me["id"].(string), "i-nope", "i-nope"}, "properties": []string{"email"}})
	if asJSON(out["list"]) != `[{"email":"user@example.org","id":"`+me["id"].(string)+`"}]` || asJSON(out["notFound"]) != `["i-nope"]` {
		t.Errorf("answer %v", out)
	}
	name, out := f.call("Identity/get", map[string]any{"ids": nil, "properties": []string{"signature"}})
	if name != "error" || out["type"] != "invalidArguments" {
		t.Errorf("unknown property: %s %v", name, out)
	}
}

func TestIdentitySet(t *testing.T) {
	f := newWritableFixture(t)
	_, out := f.call("Identity/get", map[string]any{"ids": []string{}})
	start := out["state"].(string)

	r := f.request([]any{
		[]any{"Identity/set", map[string]any{"accountId": f.acct, "ifInState": start, "create": map[string]any{
			"alias": map[string]any{"email": "alias@example.net", "name": "Alias",
				"replyTo":       []any{map[string]any{"name": "Replies", "email": "replies@example.net"}},
				"bcc":           []any{map[string]any{"name": nil, "email": "copy@example.org"}},
				"textSignature": "-- \nAlias", "htmlSignature": "<p>Alias</p>"},
			"elsewhere": map[string]any{"email": "me@example.com"},
			"no-email":  map[string]any{"name": "Nobody"},
			"bad-email": map[string]any{"email": "not an address"},
			"server":    map[string]any{"email": "a@example.net", "mayDelete": false},
			"unknown":   map[string]any{"email": "b@example.net", "colour": "blue"},
			"newline":   map[string]any{"email": "c@example.net", "name": "Line\r\nBcc: x@example.com"},
			"bad-reply": map[string]any{"email": "d@example.net", "replyTo": []any{map[string]any{"email": "x"}}},
		}}, "0"},
		[]any{"Identity/set", map[string]any{"accountId": f.acct, "update": map[string]any{
			"#alias": map[string]any{"name": "Alias Two"},
		}}, "1"},
	})
	out = r[0][1].(map[string]any)
	created := out["created"].(map[string]any)
	alias := created["alias"].(map[string]any)
	if len(created) != 1 || alias["mayDelete"] != true || alias["id"] == "" {
		t.Errorf("created %v", created)
	}
	notCreated := out["notCreated"].(map[string]any)
	for cid, want := range map[string]string{
		"elsewhere": "forbiddenFrom", "no-email": "invalidProperties", "bad-email": "invalidProperties",
		"server": "invalidProperties", "unknown": "invalidProperties", "newline": "invalidProperties", "bad-reply": "invalidProperties",
	} {
		if e, _ := notCreated[cid].(map[string]any); e["type"] != want {
			t.Errorf("%s: %v", cid, notCreated[cid])
		}
	}
	if out["oldState"] != start || out["newState"] == start {
		t.Errorf("states %v %v", out["oldState"], out["newState"])
	}
	if r[1][0] != "Identity/set" || asJSON(r[1][1].(map[string]any)["updated"]) != `{"#alias":null}` {
		t.Errorf("update by creation id: %v", r[1])
	}

	got := f.identities()["alias@example.net"]
	if got["name"] != "Alias Two" || asJSON(got["replyTo"]) != `[{"email":"replies@example.net","name":"Replies"}]` ||
		asJSON(got["bcc"]) != `[{"email":"copy@example.org","name":null}]` || got["textSignature"] != "-- \nAlias" || got["mayDelete"] != true {
		t.Errorf("identity %s", asJSON(got))
	}
	id := got["id"].(string)
	me := f.identities()["user@example.org"]["id"].(string)

	_, out = f.call("Identity/set", map[string]any{"update": map[string]any{
		id:       map[string]any{"email": "alias@example.net", "replyTo": nil, "htmlSignature": ""},
		me:       map[string]any{"name": "Me"},
		"i-nope": map[string]any{"name": "x"},
	}})
	if up, _ := out["updated"].(map[string]any); len(up) != 2 || !hasKey(up, id) || !hasKey(up, me) || out["notUpdated"].(map[string]any)["i-nope"].(map[string]any)["type"] != "notFound" {
		t.Errorf("updates %v", out)
	}
	ids := f.identities()
	if ids["alias@example.net"]["replyTo"] != nil || ids["user@example.org"]["name"] != "Me" {
		t.Errorf("after updates %v", ids)
	}

	_, out = f.call("Identity/set", map[string]any{"update": map[string]any{
		id: map[string]any{"email": "other@example.net"},
	}})
	if e := out["notUpdated"].(map[string]any)[id].(map[string]any); e["type"] != "invalidProperties" {
		t.Errorf("changing the address: %v", e)
	}
	_, out = f.call("Identity/set", map[string]any{"update": map[string]any{
		id: map[string]any{"replyTo/0": map[string]any{"email": "x@example.net"}},
	}})
	if e := out["notUpdated"].(map[string]any)[id].(map[string]any); e["type"] != "invalidPatch" {
		t.Errorf("patching inside: %v", e)
	}
	_, out = f.call("Identity/set", map[string]any{"update": map[string]any{
		id: map[string]any{"mayDelete": false},
	}})
	if e := out["notUpdated"].(map[string]any)[id].(map[string]any); e["type"] != "invalidProperties" {
		t.Errorf("setting mayDelete: %v", e)
	}

	_, out = f.call("Identity/set", map[string]any{"destroy": []string{me, id, "i-nope"}})
	if asJSON(out["destroyed"]) != `["`+id+`"]` {
		t.Errorf("destroyed %v", out["destroyed"])
	}
	nd := out["notDestroyed"].(map[string]any)
	if nd[me].(map[string]any)["type"] != "forbidden" || nd["i-nope"].(map[string]any)["type"] != "notFound" {
		t.Errorf("not destroyed %v", nd)
	}

	_, out = f.call("Identity/changes", map[string]any{"sinceState": start})
	if asJSON(out["created"]) != `[]` || asJSON(out["updated"]) != `["`+me+`"]` || asJSON(out["destroyed"]) != `[]` {
		// The alias was made and destroyed since start, so a client that
		// never saw it hears nothing of it.
		t.Errorf("changes %v", out)
	}

	name, out := f.call("Identity/set", map[string]any{"ifInState": start, "update": map[string]any{me: map[string]any{"name": "x"}}})
	if name != "error" || out["type"] != "stateMismatch" {
		t.Errorf("stale state: %s %v", name, out)
	}
}

func TestIdentitySetReadOnly(t *testing.T) {
	f := newFixture(t)
	name, out := f.call("Identity/set", map[string]any{"create": map[string]any{"a": map[string]any{"email": "a@example.net"}}})
	if name != "error" || out["type"] != "accountReadOnly" {
		t.Errorf("%s %v", name, out)
	}
}

func hasKey(m map[string]any, k string) bool {
	_, ok := m[k]
	return ok
}
