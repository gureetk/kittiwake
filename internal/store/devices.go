package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
)

// A device password is 24 random characters from the same alphabet as
// ids, 120 bits in all, written in groups of four for typing on a phone.
// That is far beyond guessing, so a keyed hash is enough to keep it; a slow
// hash would add nothing but time.
const passwordChars = 24

// Device is one device that may sign in to the JMAP server.
type Device struct {
	Name     string
	Created  time.Time
	LastUsed time.Time // zero if never; kept to the hour
}

// deviceNameRE says what a device's label may look like.
var deviceNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ErrDeviceExists is returned by AddDevice for a name already in use.
var ErrDeviceExists = errors.New("a device with that name exists")

// ErrNoDevice is returned by RemoveDevice for a name not in use.
var ErrNoDevice = errors.New("no device with that name")

// AddDevice makes a password for a new device and returns it. The password
// is not kept, only its hash, so this is the one time it can be shown.
func (a *Account) AddDevice(ctx context.Context, name string) (string, error) {
	if !deviceNameRE.MatchString(name) {
		return "", errors.New("a device name is 1 to 64 letters, digits, dots, hyphens and underscores, starting with a letter or digit")
	}
	b := make([]byte, 15) // 120 bits
	rand.Read(b)          // never fails, as documented
	raw := lowerBase32.EncodeToString(b)[:passwordChars]
	var groups []string
	for i := 0; i < len(raw); i += 4 {
		groups = append(groups, raw[i:i+4])
	}
	password := strings.Join(groups, "-")

	err := a.st.write(ctx, func(tx *sql.Tx) error {
		var taken bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM devices WHERE account = ? AND name = ?)", a.key, name).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrDeviceExists
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO devices (account, name, hash, created) VALUES (?, ?, ?, ?)",
			a.key, name, a.passwordHash(password), time.Now().Unix())
		return err
	})
	if err != nil {
		return "", err
	}
	return password, nil
}

// Devices lists the devices that may sign in, by name.
func (a *Account) Devices(ctx context.Context) ([]Device, error) {
	rows, err := a.st.db.QueryContext(ctx, "SELECT name, created, last_used FROM devices WHERE account = ? ORDER BY name", a.key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Device
	for rows.Next() {
		var (
			d        Device
			created  int64
			lastUsed sql.NullInt64
		)
		if err := rows.Scan(&d.Name, &created, &lastUsed); err != nil {
			return nil, err
		}
		d.Created = time.Unix(created, 0).UTC()
		if lastUsed.Valid {
			d.LastUsed = time.Unix(lastUsed.Int64, 0).UTC()
		}
		list = append(list, d)
	}
	return list, rows.Err()
}

// RemoveDevice takes away a device's password. The device can no longer
// sign in.
func (a *Account) RemoveDevice(ctx context.Context, name string) error {
	res, err := a.st.db.ExecContext(ctx, "DELETE FROM devices WHERE account = ? AND name = ?", a.key, name)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNoDevice
	}
	return nil
}

// CheckPassword returns the name of the device a password belongs to, and
// false if it belongs to none. Spaces, hyphens and the case of letters do
// not matter, since the password may have been typed on a phone.
func (a *Account) CheckPassword(ctx context.Context, password string) (string, bool, error) {
	var name string
	var lastUsed sql.NullInt64
	err := a.st.db.QueryRowContext(ctx, "SELECT name, last_used FROM devices WHERE account = ? AND hash = ?",
		a.key, a.passwordHash(password)).Scan(&name, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	// Writing on every sign-in would be a write per request; the hour is
	// enough to tell a device in use from one that is not.
	hour := time.Now().Truncate(time.Hour).Unix()
	if !lastUsed.Valid || lastUsed.Int64 != hour {
		if _, err := a.st.db.ExecContext(ctx, "UPDATE devices SET last_used = ? WHERE account = ? AND name = ?", hour, a.key, name); err != nil {
			return "", false, err
		}
	}
	return name, true, nil
}

// passwordHash returns the lookup hash of a device password, written the
// way AddDevice writes it.
func (a *Account) passwordHash(password string) []byte {
	normal := strings.Map(func(r rune) rune {
		switch {
		case r == '-' || r == ' ' || r == '\t':
			return -1
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return r
	}, password)
	return a.st.seal.hash("device password", normal)
}
