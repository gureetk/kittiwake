package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func identityEmails(t *testing.T, a *Account) []string {
	t.Helper()
	list, err := a.Identities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, id := range list {
		mark := ""
		if id.Configured {
			mark = "*"
		}
		out = append(out, mark+id.Email)
	}
	return out
}

func TestIdentities(t *testing.T) {
	_, a := open(t)
	ctx := context.Background()
	start, err := a.State(ctx, TypeIdentity)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.SyncIdentities(ctx, []string{"me@example.org", "*@example.net"}, "Me"); err != nil {
		t.Fatal(err)
	}
	if got := identityEmails(t, a); !slices.Equal(got, []string{"*me@example.org", "**@example.net"}) {
		t.Errorf("identities %q", got)
	}
	list, _ := a.Identities(ctx)
	if list[0].Name != "Me" || list[0].ReplyTo != nil || list[0].Bcc != nil {
		t.Errorf("configured identity %+v", list[0])
	}
	ch, err := a.Changes(ctx, TypeIdentity, start, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.Created) != 2 {
		t.Errorf("changes %+v", ch)
	}

	// Syncing again, with the address in another case, changes nothing.
	state, _ := a.State(ctx, TypeIdentity)
	if err := a.SyncIdentities(ctx, []string{"ME@example.org", "*@example.net"}, "Someone else"); err != nil {
		t.Fatal(err)
	}
	if again, _ := a.State(ctx, TypeIdentity); again != state {
		t.Error("a sync with nothing new moved the state")
	}

	name := "Reply"
	id, err := a.AddIdentity(ctx, Identity{
		Name: "Alias", Email: "alias@example.net",
		ReplyTo:       []EmailAddress{{Name: &name, Email: "reply@example.net"}},
		TextSignature: "-- \nAlias",
	})
	if err != nil {
		t.Fatal(err)
	}
	list, _ = a.Identities(ctx)
	got := list[2]
	if got.ID != id || got.Configured || got.Name != "Alias" || len(got.ReplyTo) != 1 || *got.ReplyTo[0].Name != "Reply" || got.TextSignature != "-- \nAlias" {
		t.Errorf("added identity %+v", got)
	}

	got.Name, got.HTMLSignature, got.ReplyTo = "Alias 2", "<b>Alias</b>", nil
	if err := a.UpdateIdentity(ctx, got); err != nil {
		t.Fatal(err)
	}
	list, _ = a.Identities(ctx)
	if list[2].Name != "Alias 2" || list[2].HTMLSignature != "<b>Alias</b>" || list[2].ReplyTo != nil {
		t.Errorf("updated identity %+v", list[2])
	}

	// An address the configuration no longer lists loses its identity; the
	// one a client made stays.
	state, _ = a.State(ctx, TypeIdentity)
	if err := a.SyncIdentities(ctx, []string{"me@example.org"}, "Me"); err != nil {
		t.Fatal(err)
	}
	if got := identityEmails(t, a); !slices.Equal(got, []string{"*me@example.org", "alias@example.net"}) {
		t.Errorf("identities after the configuration changed %q", got)
	}
	ch, _ = a.Changes(ctx, TypeIdentity, state, 0)
	if len(ch.Destroyed) != 1 || len(ch.Created) != 0 {
		t.Errorf("changes %+v", ch)
	}

	if err := a.RemoveIdentity(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveIdentity(ctx, id); !errors.Is(err, ErrNoIdentity) {
		t.Errorf("removing again: %v", err)
	}
	if err := a.UpdateIdentity(ctx, Identity{ID: id}); !errors.Is(err, ErrNoIdentity) {
		t.Errorf("updating a removed one: %v", err)
	}
	if got := identityEmails(t, a); !slices.Equal(got, []string{"*me@example.org"}) {
		t.Errorf("identities %q", got)
	}
}

func TestIdentityLimit(t *testing.T) {
	_, a := open(t)
	ctx := context.Background()
	for i := 0; i < MaxIdentities; i++ {
		if _, err := a.AddIdentity(ctx, Identity{Email: "me@example.org"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.AddIdentity(ctx, Identity{Email: "me@example.org"}); !errors.Is(err, ErrTooManyIdentities) {
		t.Errorf("one more: %v", err)
	}
}

func TestIdentitiesBelongToTheirAccount(t *testing.T) {
	st, a := open(t)
	ctx := context.Background()
	b, err := st.Account(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.AddIdentity(ctx, Identity{Email: "me@example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if list, _ := b.Identities(ctx); len(list) != 0 {
		t.Errorf("the other account sees %+v", list)
	}
	if err := b.RemoveIdentity(ctx, id); !errors.Is(err, ErrNoIdentity) {
		t.Errorf("removed through the other account: %v", err)
	}
}
