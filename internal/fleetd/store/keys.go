package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bbockelm/htc-fleet/internal/fleetd/seal"
)

// What is secret in a row is kept in its column data, sealed, with its key in
// data_dek. A row whose data_dek is NULL is not sealed: it was written while
// the service had no key.
//
// sealedTables are the tables with such rows, by the column that names a row.
var sealedTables = []struct{ table, id string }{
	{"sessions", "id_hash"},
	{"logins", "state_hash"},
	{"secrets", "name"},
}

// sealContext binds a sealed value to its row.
func sealContext(table, id string) []byte { return []byte(table + "\x00" + id) }

// errUnsealed is a row that is not sealed, read while the service has a key.
var errUnsealed = errors.New("the row is not encrypted")

// sealRecord returns what to store of a record in a row.
func (s *Store) sealRecord(table, id string, record any) (data, dek []byte, err error) {
	plain := []byte(toJSON(record))
	if s.sealer == nil {
		return plain, nil, nil
	}
	return s.sealer.Seal(plain, sealContext(table, id))
}

// openRecord reads a record from what sealRecord returned. With a key, a row
// that is not sealed is refused: sealing those rows is the first thing UseKeys
// does.
func (s *Store) openRecord(table, id string, data, dek []byte, record any) error {
	plain := data
	switch {
	case len(dek) == 0 && s.sealer != nil:
		return errUnsealed
	case len(dek) == 0:
	case s.sealer == nil:
		return fmt.Errorf("a row of %s is encrypted, and the service has no key", table)
	default:
		var err error
		if plain, err = s.sealer.Open(data, dek, sealContext(table, id)); err != nil {
			return err
		}
	}
	return json.Unmarshal(plain, record)
}

// KeySetup is what UseKeys found and did.
type KeySetup struct {
	// Source is where the database KEK came from: "file", "signing_keys",
	// or "" if there is none and nothing is encrypted.
	Source string
	// WrappedUnder names the signing keys that the KEK was already kept
	// under, and Added those that it is now kept under too.
	WrappedUnder, Added []string
	// Sealed is how many rows were not encrypted and now are.
	Sealed int
}

// UseKeys opens or makes the database KEK, and encrypts with it from now on.
// It is called once, before anything else is stored.
//
//   - With a KEK file, the KEK is derived from it and the salt in
//     kek_metadata, made on first use. It is also kept under each signing
//     key, so that the file can later be removed. A file that does not give
//     the KEK the signing keys hold is refused.
//   - Without one, the KEK is opened with whichever signing key opens one of
//     the wrappings in db_kek_wraps, and kept under any key that has none yet.
//     If none opens one, or the database was encrypted with a KEK file that
//     is no longer named, it is refused: a new KEK would leave everything
//     encrypted under the old one unreadable.
//   - With no wrappings, no salt and signing keys, a KEK is made and kept
//     under each.
//   - With no KEK file and no signing keys, nothing is encrypted.
//
// Then the rows that are not encrypted are.
func (s *Store) UseKeys(ctx context.Context, kekFile string, keys []seal.SigningKey) (*KeySetup, error) {
	var setup *KeySetup
	var sealer *seal.Sealer
	err := s.tx(ctx, func(t *sql.Tx) error {
		var err error
		sealer, setup, err = s.resolveKEK(ctx, t, kekFile, keys)
		return err
	})
	if err != nil || sealer == nil {
		return setup, err
	}
	s.sealer = sealer
	setup.Sealed, err = s.sealRows(ctx)
	return setup, err
}

// resetHint is how to start over when the KEK is lost.
const resetHint = "To start over, losing every session, sign-in in flight and request in progress, stop the service and run " +
	"sqlite3 fleet.db '" + resetSQL + "'"

// resetSQL forgets the database KEK and everything encrypted under it.
const resetSQL = "DELETE FROM sessions; DELETE FROM logins; DELETE FROM secrets; DELETE FROM db_kek_wraps; DELETE FROM kek_metadata"

func (s *Store) resolveKEK(ctx context.Context, t *sql.Tx, kekFile string, keys []seal.SigningKey) (*seal.Sealer, *KeySetup, error) {
	wraps, err := readWraps(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	salt, err := readSalt(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	setup := &KeySetup{WrappedUnder: wrapNames(wraps)}

	// What the signing keys say the KEK is, if any of them can.
	var wrapped []byte
	var opened []bool
	if len(wraps) > 0 && len(keys) > 0 {
		wrapped, opened, err = seal.UnwrapKEK(wraps, keys)
		if err != nil && !errors.Is(err, seal.ErrNoKey) {
			return nil, nil, err
		}
		defer clear(wrapped)
	}

	var kek []byte
	switch {
	case kekFile != "":
		if len(wraps) > 0 && len(salt) == 0 {
			// The KEK was made under the signing keys. One derived from the
			// file would be a second.
			return nil, nil, fmt.Errorf("database.kek_file is set, but this database's KEK was made under the signing keys "+
				"(%s) and cannot come from a file: remove database.kek_file", names(setup.WrappedUnder))
		}
		fileKey, err := seal.LoadKEKFile(kekFile)
		if err != nil {
			return nil, nil, fmt.Errorf("database.kek_file: %w", err)
		}
		defer clear(fileKey)
		if len(salt) == 0 {
			if err := noSealedRows(ctx, t); err != nil {
				return nil, nil, err
			}
			salt = seal.NewSalt()
			if _, err := t.ExecContext(ctx, `INSERT INTO kek_metadata (id, salt, created_at) VALUES (1, ?, ?)`, salt, millis(s.now())); err != nil {
				return nil, nil, err
			}
		}
		if kek, err = seal.DeriveKEK(fileKey, salt); err != nil {
			return nil, nil, err
		}
		defer clear(kek)
		if wrapped != nil && !bytes.Equal(wrapped, kek) {
			return nil, nil, fmt.Errorf("database.kek_file %s does not give the KEK that this database is encrypted under "+
				"(the signing keys hold another): restore the original file, or remove database.kek_file to open the database "+
				"with the signing keys", kekFile)
		}
		setup.Source = "file"

	case wrapped != nil:
		kek, setup.Source = wrapped, "signing_keys"

	case len(wraps) > 0:
		hint := "Make one of those keys available again, as pool_tokens.signing_key_file or in database.signing_key_files"
		if len(salt) > 0 {
			hint += ", or set database.kek_file to the file that this database was first encrypted with"
		}
		return nil, nil, fmt.Errorf("this database's KEK is kept under the signing keys %s, and none of the available ones (%s) "+
			"opens it; refusing to start rather than make a new KEK, under which nothing encrypted could be read. %s. %s",
			names(setup.WrappedUnder), names(keyNames(keys)), hint, resetHint)

	case len(salt) > 0:
		return nil, nil, fmt.Errorf("this database was encrypted with database.kek_file, which is no longer set, and its KEK "+
			"is kept under no signing key; refusing to start rather than make a new KEK. Set database.kek_file to the "+
			"original file; started so once with a signing key available, the file can then be removed. %s", resetHint)

	case len(keys) == 0:
		if err := noSealedRows(ctx, t); err != nil {
			return nil, nil, err
		}
		return nil, setup, nil

	default:
		if err := noSealedRows(ctx, t); err != nil {
			return nil, nil, err
		}
		kek = seal.NewKEK()
		defer clear(kek)
		setup.Source = "signing_keys"
	}

	for i, k := range keys {
		if i < len(opened) && opened[i] {
			continue
		}
		w, err := seal.WrapKEK(kek, k)
		if err != nil {
			return nil, nil, err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO db_kek_wraps (key_id, salt, nonce, wrapped, created_at) VALUES (?,?,?,?,?)`,
			w.KeyID, w.Salt, w.Nonce, w.Wrapped, millis(s.now())); err != nil {
			return nil, nil, err
		}
		setup.Added = append(setup.Added, k.ID)
	}
	sealer, err := seal.New(kek)
	return sealer, setup, err
}

// noSealedRows refuses to make a KEK while rows are encrypted under one that
// the database no longer holds.
func noSealedRows(ctx context.Context, t *sql.Tx) error {
	for _, st := range sealedTables {
		var n int
		//nolint:gosec // names from sealedTables
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+st.table+` WHERE data_dek IS NOT NULL`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%d rows of %s are encrypted under a KEK that this database no longer holds; "+
				"refusing to make a new one. %s", n, st.table, resetHint)
		}
	}
	return nil
}

// sealRows encrypts the rows that are not.
func (s *Store) sealRows(ctx context.Context) (int, error) {
	n := 0
	err := s.tx(ctx, func(t *sql.Tx) error {
		for _, st := range sealedTables {
			type row struct {
				id   string
				data []byte
			}
			var todo []row
			//nolint:gosec // names from sealedTables
			err := each(ctx, t, func(scan func(...any) error) error {
				var r row
				err := scan(&r.id, &r.data)
				todo = append(todo, r)
				return err
			}, `SELECT `+st.id+`, data FROM `+st.table+` WHERE data_dek IS NULL`)
			if err != nil {
				return err
			}
			for _, r := range todo {
				data, dek, err := s.sealer.Seal(r.data, sealContext(st.table, r.id))
				if err != nil {
					return err
				}
				//nolint:gosec // names from sealedTables
				if _, err := t.ExecContext(ctx, `UPDATE `+st.table+` SET data = ?, data_dek = ? WHERE `+st.id+` = ?`, data, dek, r.id); err != nil {
					return err
				}
				n++
			}
		}
		return nil
	})
	return n, err
}

func readWraps(ctx context.Context, q querier) ([]seal.Wrap, error) {
	var out []seal.Wrap
	err := each(ctx, q, func(scan func(...any) error) error {
		var w seal.Wrap
		err := scan(&w.KeyID, &w.Salt, &w.Nonce, &w.Wrapped)
		out = append(out, w)
		return err
	}, `SELECT key_id, salt, nonce, wrapped FROM db_kek_wraps ORDER BY id`)
	return out, err
}

func readSalt(ctx context.Context, q querier) ([]byte, error) {
	var salt []byte
	err := q.QueryRowContext(ctx, `SELECT salt FROM kek_metadata WHERE id = 1`).Scan(&salt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return salt, err
}

func wrapNames(wraps []seal.Wrap) []string {
	var out []string
	for _, w := range wraps {
		out = append(out, w.KeyID)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func keyNames(keys []seal.SigningKey) []string {
	var out []string
	for _, k := range keys {
		out = append(out, k.ID)
	}
	return out
}

func names(n []string) string {
	if len(n) == 0 {
		return "none"
	}
	return strings.Join(n, ", ")
}
