package jmapmail

import (
	"slices"
	"testing"

	"github.com/gureetk/kittiwake/internal/jmap"
)

// fetches counts the fetches the mail server has been asked for.
func (f *fixture) fetches() int {
	n := 0
	for _, c := range f.imap.Commands() {
		if c == "UID FETCH" {
			n++
		}
	}
	return n
}

// A message is put together from parts the client names, and it may name
// one of them as often as it likes. The size allowed is held to while the
// message is built: the parts past it are not even fetched.
func TestCreateIsHeldToTheSizeAllowed(t *testing.T) {
	const allowed = 4000
	f := newFixtureWith(t, fixtureOptions{writable: true, limits: func() jmap.Limits {
		l := jmap.DefaultLimits
		l.MaxSizeUpload = allowed
		return l
	}()})
	whole := messageBlob(f.id("attachment"))
	size := int(f.get(f.id("attachment"), map[string]any{"properties": []string{"size"}})["size"].(float64))
	if size < 300 || size > allowed/3 {
		t.Fatalf("the message used as a part is %d bytes, which does not suit this test", size)
	}
	email := func(times int) map[string]any {
		var parts []map[string]any
		for range times {
			parts = append(parts, map[string]any{"blobId": whole, "type": "application/octet-stream", "name": "again.eml"})
		}
		return map[string]any{
			"mailboxIds":  map[string]bool{f.mailbox("Projects/Garden"): true},
			"subject":     "The same thing many times",
			"attachments": parts,
		}
	}

	f.create(email(2)) // under the limit: made as ever

	before := f.fetches()
	out := f.set(map[string]any{"create": map[string]any{"k1": email(200)}})
	if e := setErr(out, "notCreated", "k1"); e["type"] != "tooLarge" {
		t.Fatalf("200 copies of a part: %v", out)
	}
	// Base64 makes each copy a third larger, so the limit is passed well
	// within allowed/size copies.
	if got, most := f.fetches()-before, allowed/size+1; got > most {
		t.Errorf("%d parts were fetched for a message that could hold %d at most", got, most)
	}
}

// One Email/get returns so much text and no more, however many messages
// and parts it is asked for; what is left out is marked as cut.
func TestBodyValuesOfACallAreBounded(t *testing.T) {
	f := newFixture(t)
	names := []string{"plain", "alternative", "reply"}
	get := func() (total int, cut int, values map[string]map[string]any) {
		t.Helper()
		var ids []string
		for _, n := range names {
			ids = append(ids, f.id(n))
		}
		_, out := f.call("Email/get", map[string]any{"ids": ids, "properties": []string{"bodyValues"}, "fetchAllBodyValues": true})
		list := out["list"].([]any)
		if len(list) != len(names) {
			t.Fatalf("found %d of %d messages: %v", len(list), len(names), out)
		}
		values = map[string]map[string]any{}
		for _, m := range list {
			m := m.(map[string]any)
			name := names[slices.Index(ids, m["id"].(string))]
			for part, v := range m["bodyValues"].(map[string]any) {
				v := v.(map[string]any)
				values[name+"/"+part] = v
				total += len(v["value"].(string))
				if v["isTruncated"] == true {
					cut++
				}
			}
		}
		return total, cut, values
	}

	all, cut, values := get()
	if cut != 0 || len(values) < 4 {
		t.Fatalf("with room for everything, %d of %d values are cut", cut, len(values))
	}

	const room = 30
	saved := maxValuesPerGet
	maxValuesPerGet = room
	t.Cleanup(func() { maxValuesPerGet = saved })
	total, cut, bounded := get()
	if total > room || total == 0 {
		t.Errorf("%d bytes of text came back with room for %d (and %d without a limit)", total, room, all)
	}
	if len(bounded) != len(values) || cut < len(values)-1 {
		t.Errorf("%d values, %d of them marked as cut: %v", len(bounded), cut, bounded)
	}
	for key, v := range bounded {
		if whole := values[key]["value"].(string); v["isTruncated"] != true && v["value"] != whole {
			t.Errorf("%s is shorter than it was and not marked: %q for %q", key, v["value"], whole)
		}
	}
}
