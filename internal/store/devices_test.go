package store

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestDevices(t *testing.T) {
	_, a := open(t)
	ctx := context.Background()

	password, err := a.AddDevice(ctx, "phone")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-z2-7]{4}(-[a-z2-7]{4}){5}$`).MatchString(password) {
		t.Fatalf("password %q is not six groups of four", password)
	}
	other, err := a.AddDevice(ctx, "tablet")
	if err != nil {
		t.Fatal(err)
	}
	if other == password {
		t.Fatal("two devices got the same password")
	}
	if _, err := a.AddDevice(ctx, "phone"); !errors.Is(err, ErrDeviceExists) {
		t.Fatalf("a second device named phone: %v", err)
	}
	for _, bad := range []string{"", "-x", "with space", strings.Repeat("x", 65), "ünicode"} {
		if _, err := a.AddDevice(ctx, bad); err == nil {
			t.Errorf("device name %q was accepted", bad)
		}
	}

	// The password works as shown, without its hyphens, in capitals and
	// with spaces between the groups.
	for _, typed := range []string{password, strings.ReplaceAll(password, "-", ""), strings.ToUpper(password), strings.ReplaceAll(password, "-", " ")} {
		name, ok, err := a.CheckPassword(ctx, typed)
		if err != nil || !ok || name != "phone" {
			t.Errorf("CheckPassword(%q) = %q, %v, %v", typed, name, ok, err)
		}
	}
	for _, wrong := range []string{"", "phone", password + "a", password[:len(password)-1]} {
		if _, ok, err := a.CheckPassword(ctx, wrong); ok || err != nil {
			t.Errorf("CheckPassword(%q) = %v, %v", wrong, ok, err)
		}
	}

	list, err := a.Devices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "phone" || list[1].Name != "tablet" {
		t.Fatalf("devices %+v", list)
	}
	if time.Since(list[0].LastUsed) > 2*time.Hour || !list[1].LastUsed.IsZero() || list[0].Created.IsZero() {
		t.Errorf("devices %+v", list)
	}

	if err := a.RemoveDevice(ctx, "phone"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := a.CheckPassword(ctx, password); ok {
		t.Fatal("a removed device can still sign in")
	}
	if err := a.RemoveDevice(ctx, "phone"); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("removing it again: %v", err)
	}
	if _, ok, _ := a.CheckPassword(ctx, other); !ok {
		t.Fatal("removing one device took away another's password")
	}
}

// A password belongs to one account only.
func TestDevicesBelongToTheirAccount(t *testing.T) {
	st, a := open(t)
	b, err := st.Account(context.Background(), "work")
	if err != nil {
		t.Fatal(err)
	}
	password, err := a.AddDevice(context.Background(), "phone")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := b.CheckPassword(context.Background(), password); ok {
		t.Fatal("one account's password works for another")
	}
}
