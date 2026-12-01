// Package store keeps the index that JMAP mode works from: a permanent ID
// for every folder and message, which folder and UID each message is at now,
// the header fields of each message, threads, and a log of changes from
// which JMAP states are made.
//
// The mail server stays the only copy of the mail. The index is one SQLite
// file that can be deleted at any time; it is then built again from the
// mailbox, and clients start over with new IDs.
//
// Columns holding mail content, addresses or folder names are encrypted
// under a key kept outside the database (see Key), so that a copy of the
// file, in a backup for instance, does not give them away. The key is on the
// same machine while Kittiwake runs, so this does not protect against
// someone who controls that machine.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	_ "github.com/ncruces/go-sqlite3/driver" // registers "sqlite3"
)

// Store is an open index.
type Store struct {
	db   *sql.DB
	seal *sealer

	// generation is chosen when the file is made and starts every state
	// string, so that a state from a file that has since been deleted and
	// built again is never mistaken for one from this file.
	generation string

	// tombstones is how many destroyed objects of each type the change log
	// remembers, and uploadLimit how many bytes of uploads an account may
	// have. Tests lower them.
	tombstones  int
	uploadLimit int64

	// waiting holds, for each account, a channel that is closed at the
	// account's next change. See Account.Changed.
	mu      sync.Mutex
	waiting map[int64]chan struct{}
}

// ErrWrongKey is returned by Open when the index was made with another key.
var ErrWrongKey = errors.New("the index was made with a different key; use that key, or delete the index file to build it again from the mailbox")

// ErrTooNew is returned by Open for an index made by a newer Kittiwake.
var ErrTooNew = errors.New("the index was made by a newer version of Kittiwake")

// Open opens the index at path, making it if it does not exist and
// bringing its schema up to date.
func Open(path string, key Key) (*Store, error) {
	// SQLite makes a new file readable by everyone, short of a umask that
	// says otherwise. The index is made here first so that it is not.
	if f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.Close()
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}

	// The busy timeout lets a write wait for another one to finish instead
	// of failing. WAL lets readers go on while a write is under way.
	// "secure_delete" overwrites what is deleted, so that removed rows do
	// not linger in the file.
	query := url.Values{"_pragma": {
		"busy_timeout(10000)",
		"journal_mode(wal)",
		"foreign_keys(on)",
		"synchronous(normal)",
		"secure_delete(on)",
	}}
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: query.Encode()}).String()
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, seal: newSealer(key), tombstones: defaultTombstones, uploadLimit: MaxUploads, waiting: make(map[int64]chan struct{})}
	if err := s.prepare(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the index.
func (s *Store) Close() error { return s.db.Close() }

// prepare brings the schema up to date and checks the key.
func (s *Store) prepare() error {
	ctx := context.Background()
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("reading the index: %w", err)
	}
	if version > len(migrations) {
		return ErrTooNew
	}
	for ; version < len(migrations); version++ {
		err := s.write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[version]); err != nil {
				return err
			}
			if version == 0 {
				if _, err := tx.ExecContext(ctx, "INSERT INTO meta (name, value) VALUES ('key_check', ?), ('generation', ?)",
					s.seal.keyCheck(), randomString(6)); err != nil {
					return err
				}
			}
			// PRAGMA takes no parameters; the number is ours.
			_, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(version+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("updating the index to version %d: %w", version+1, err)
		}
	}

	var check []byte
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE name = 'key_check'").Scan(&check); err != nil {
		return fmt.Errorf("reading the index: %w", err)
	}
	if subtle.ConstantTimeCompare(check, s.seal.keyCheck()) != 1 {
		return ErrWrongKey
	}
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE name = 'generation'").Scan(&s.generation); err != nil {
		return fmt.Errorf("reading the index: %w", err)
	}
	return nil
}

// write runs fn in a transaction that may change the index, and commits it
// if fn returns nil.
func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// read runs fn in a transaction that sees one consistent state of the
// index and changes nothing.
func (s *Store) read(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

// Account is one account's part of the index.
type Account struct {
	st   *Store
	key  int64
	name string
	id   string
}

// Account returns the part of the index that belongs to the account with
// the given label, making it if need be.
func (s *Store) Account(ctx context.Context, name string) (*Account, error) {
	if name == "" {
		return nil, errors.New("store: an account needs a name")
	}
	var key int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO accounts (name) VALUES (?) ON CONFLICT (name) DO NOTHING", name); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "SELECT account FROM accounts WHERE name = ?", name).Scan(&key)
	})
	if err != nil {
		return nil, err
	}
	return &Account{st: s, key: key, name: name, id: AccountID(name)}, nil
}

// Name returns the account's label from the configuration.
func (a *Account) Name() string { return a.name }

// ID returns the account's JMAP id.
func (a *Account) ID() string { return a.id }

// AccountID returns the JMAP id of the account with the given label. It
// depends on the label alone, so that it stays the same when the index is
// built again and a client does not lose track of the account.
func AccountID(name string) string {
	sum := sha256.Sum256([]byte("kittiwake account\x00" + name))
	return "a" + lowerBase32.EncodeToString(sum[:])[:12]
}

// lowerBase32 writes IDs in characters that JMAP allows in an id and that
// read clearly: lower-case letters and the digits 2 to 7.
var lowerBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// randomString returns n random characters from lowerBase32.
func randomString(n int) string {
	b := make([]byte, (n*5+7)/8)
	rand.Read(b) // never fails, as documented
	return lowerBase32.EncodeToString(b)[:n]
}

// newID returns a new JMAP id: a letter that says what kind of object it
// names, then 64 random bits. Ids are never reused, also not after the
// index is built again.
func newID(kind byte) string {
	b := make([]byte, 8)
	rand.Read(b) // never fails, as documented
	return string(kind) + lowerBase32.EncodeToString(b)
}

// context strings for sealed values, which tie each one to its row.
func (a *Account) sealContext(column, id string) string {
	return column + "/" + strconv.FormatInt(a.key, 10) + "/" + id
}

// hashMessageID returns the lookup hash of a Message-ID. Angle brackets and
// surrounding space are not part of it, and neither is the case of the
// domain, which mail software changes freely.
func (a *Account) hashMessageID(id string) []byte {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "<")
	id = strings.TrimSuffix(id, ">")
	if id == "" {
		return nil
	}
	if at := strings.LastIndexByte(id, '@'); at >= 0 {
		id = id[:at] + strings.ToLower(id[at:])
	}
	return a.st.seal.hash("message-id", id)
}
