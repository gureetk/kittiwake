//go:build unix

package store

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// SQLite keeps what was written last in a log beside the index, and makes
// that file itself, for everyone to read unless the umask says otherwise.
// The log is as private as the index, also after every connection that
// used it has closed and others have taken their place.
func TestOpenKeepsTheLogPrivate(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	path := filepath.Join(t.TempDir(), "index.db")
	key := NewKey()
	ctx := context.Background()
	check := func(when string) {
		t.Helper()
		for _, name := range []string{path, path + "-wal", path + "-shm"} {
			info, err := os.Stat(name)
			if err != nil {
				t.Errorf("%s: %v", when, err)
				continue
			}
			if mode := info.Mode().Perm(); mode != 0o600 {
				t.Errorf("%s: %s has mode %04o, want 0600", when, filepath.Base(name), mode)
			}
		}
	}

	st, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Account(ctx, "personal"); err != nil {
		t.Fatal(err)
	}
	check("after a write to a new index")

	// Every connection the pool holds is closed, and the next write opens
	// a new one.
	st.db.SetMaxIdleConns(0)
	if _, err := st.Account(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	check("after the connections were replaced")

	// With the index closed SQLite has removed the two files, and the
	// index is no longer a new one when it is opened again.
	st.Close()
	st, err = Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Account(ctx, "third"); err != nil {
		t.Fatal(err)
	}
	check("after a write to the index opened again")
}

// A log left behind readable, by a Kittiwake from before this one that
// was killed, is made private when the index is opened, and so is an index
// readable by others, as one copied back from a backup can be.
func TestOpenMakesAnOldLogPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	key := NewKey()
	st, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	for _, name := range []string{path + "-wal", path + "-shm"} {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(name, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err = Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s has mode %04o, want 0600", filepath.Base(name), mode)
		}
	}
}
