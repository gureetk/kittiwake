package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func TestUploads(t *testing.T) {
	ctx := context.Background()
	st, a := open(t)
	data := []byte("From: someone\r\n\r\nhello\r\n")
	id, err := a.AddUpload(ctx, "message/rfc822", data)
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.Upload(ctx, id)
	if err != nil || got.Type != "message/rfc822" || !bytes.Equal(got.Data, data) || id[0] != 'u' {
		t.Fatalf("read back %+v, %v", got, err)
	}
	if _, err := a.Upload(ctx, "unothere"); !errors.Is(err, ErrNoUpload) {
		t.Errorf("an unknown upload: %v", err)
	}
	other, err := st.Account(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Upload(ctx, id); !errors.Is(err, ErrNoUpload) {
		t.Errorf("another account's upload: %v", err)
	}

	// An expired one is gone, and removed when the next one comes.
	if _, err := st.db.Exec("UPDATE uploads SET created = ?", time.Now().Add(-UploadLife-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Upload(ctx, id); !errors.Is(err, ErrNoUpload) {
		t.Errorf("an expired upload: %v", err)
	}
	if _, err := a.AddUpload(ctx, "text/plain", []byte("x")); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.db.QueryRow("SELECT count(*) FROM uploads").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d uploads kept, want 1", n)
	}

	st.uploadLimit = 10
	if _, err := a.AddUpload(ctx, "application/octet-stream", make([]byte, 10)); !errors.Is(err, ErrUploadsFull) {
		t.Errorf("past the limit: %v", err)
	}
}

func TestFindMessage(t *testing.T) {
	ctx := context.Background()
	a, uids, boxes := twoFolders(t)
	id, ok, err := a.FindMessage(ctx, boxes["INBOX"], "<b@x>", 1002)
	if err != nil || !ok || id != uids[2].ID {
		t.Errorf("found %q %v %v, want %q", id, ok, err, uids[2].ID)
	}
	for _, miss := range []struct {
		box, mid string
		size     int64
	}{{boxes["INBOX"], "<b@x>", 1}, {boxes["Archive"], "<b@x>", 1002}, {boxes["INBOX"], "", 1002}} {
		if _, ok, err := a.FindMessage(ctx, miss.box, miss.mid, miss.size); ok || err != nil {
			t.Errorf("%+v found: %v", miss, err)
		}
	}
}

// An upload counts against what an account may keep with a fixed amount
// on top of its data, so that uploads of nothing run out as well.
func TestEmptyUploadsCount(t *testing.T) {
	ctx := context.Background()
	st, a := open(t)
	st.uploadLimit = 2*uploadCost + 100
	if _, err := a.AddUpload(ctx, "text/plain", make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddUpload(ctx, "text/plain", nil); err != nil {
		t.Fatalf("an empty upload within the limit: %v", err)
	}
	if _, err := a.AddUpload(ctx, "text/plain", nil); !errors.Is(err, ErrUploadsFull) {
		t.Errorf("an empty upload past the limit: %v", err)
	}
}
