package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
)

// ErrNoKey is that the database has no key to encrypt a secret with.
var ErrNoKey = errors.New("the database has no key to encrypt with")

// Secret returns the random secret with a name, of size bytes, encrypted in
// the database. If there is none yet, it is the one that previous returns, or
// a new one if previous returns nil. It returns ErrNoKey if nothing is
// encrypted: a secret is never kept in the database in the clear.
func (s *Store) Secret(ctx context.Context, name string, size int, previous func() ([]byte, error)) ([]byte, error) {
	if s.sealer == nil {
		return nil, ErrNoKey
	}
	var out []byte
	err := s.tx(ctx, func(t *sql.Tx) error {
		var data, dek []byte
		var created int64
		err := t.QueryRowContext(ctx, `SELECT created_at, data, data_dek FROM secrets WHERE name = ?`, name).Scan(&created, &data, &dek)
		if err == nil {
			if len(dek) == 0 {
				return fmt.Errorf("the secret %s is not encrypted", name)
			}
			if out, err = s.sealer.Open(data, dek, sealContext("secrets", name, created)); err != nil {
				return fmt.Errorf("the secret %s: %w", name, err)
			}
			if len(out) != size {
				return fmt.Errorf("the secret %s is %d bytes, not %d", name, len(out), size)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if out, err = previous(); err != nil {
			return err
		}
		if out == nil {
			out = make([]byte, size)
			_, _ = rand.Read(out) // never fails
		}
		if len(out) != size {
			return fmt.Errorf("the secret %s is %d bytes, not %d", name, len(out), size)
		}
		created = millis(s.now())
		if data, dek, err = s.sealer.Seal(out, sealContext("secrets", name, created)); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `INSERT INTO secrets (name, created_at, data, data_dek) VALUES (?,?,?,?)`, name, created, data, dek)
		return err
	})
	return out, err
}

// Blob returns the secret value with a name, encrypted in the database. If
// there is none yet, it is the one that previous returns, or else the one
// that create returns; create is called outside any transaction, as it may take
// a while. It returns ErrNoKey if nothing is encrypted.
func (s *Store) Blob(ctx context.Context, name string, previous, create func() ([]byte, error)) ([]byte, error) {
	if s.sealer == nil {
		return nil, ErrNoKey
	}
	read := func(t *sql.Tx) ([]byte, error) {
		var data, dek []byte
		var created int64
		err := t.QueryRowContext(ctx, `SELECT created_at, data, data_dek FROM secrets WHERE name = ?`, name).Scan(&created, &data, &dek)
		if err != nil {
			return nil, err
		}
		if len(dek) == 0 {
			return nil, fmt.Errorf("the secret %s is not encrypted", name)
		}
		out, err := s.sealer.Open(data, dek, sealContext("secrets", name, created))
		if err != nil {
			return nil, fmt.Errorf("the secret %s: %w", name, err)
		}
		return out, nil
	}
	var out []byte
	err := s.tx(ctx, func(t *sql.Tx) error {
		var err error
		out, err = read(t)
		return err
	})
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	value, err := previous()
	if err == nil && value == nil {
		value, err = create()
	}
	if err != nil {
		return nil, err
	}
	if len(value) == 0 {
		return nil, fmt.Errorf("the secret %s is empty", name)
	}
	err = s.tx(ctx, func(t *sql.Tx) error {
		var err error
		// Another may have made one in the meantime.
		if out, err = read(t); !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		created := millis(s.now())
		data, dek, err := s.sealer.Seal(value, sealContext("secrets", name, created))
		if err != nil {
			return err
		}
		out = value
		_, err = t.ExecContext(ctx, `INSERT INTO secrets (name, created_at, data, data_dek) VALUES (?,?,?,?)`, name, created, data, dek)
		return err
	})
	return out, err
}
