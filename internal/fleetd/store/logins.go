package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// Login is a sign-in in flight: the browser is at the identity provider.
type Login struct {
	Verifier string `json:"verifier"` // PKCE
	Next     string `json:"next"`     // where the browser goes after
}

// SaveLogin keeps a sign-in by its state, which is secret, for life. Those
// older go, and the oldest when there are max.
func (s *Store) SaveLogin(ctx context.Context, state string, l Login, life time.Duration, maxLogins int) error {
	hash := secret.Hash(state)
	now := s.now()
	data, dek, err := s.sealRecord("logins", hash, millis(now), l)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM logins WHERE created_at < ?`, millis(now.Add(-life))); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM logins WHERE state_hash IN
			(SELECT state_hash FROM logins ORDER BY created_at DESC, state_hash LIMIT -1 OFFSET ?)`, maxLogins-1); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `INSERT INTO logins (state_hash, created_at, data, data_dek) VALUES (?,?,?,?)`,
			hash, millis(now), data, dek)
		return err
	})
}

// TakeLogin returns and forgets the sign-in with a state, so that each is
// finished at most once. It returns ErrNotFound if there is none younger than
// life, or none that opens.
func (s *Store) TakeLogin(ctx context.Context, state string, life time.Duration) (*Login, error) {
	hash := secret.Hash(state)
	var created int64
	var data, dek []byte
	err := s.db.QueryRowContext(ctx, `DELETE FROM logins WHERE state_hash = ? RETURNING created_at, data, data_dek`, hash).
		Scan(&created, &data, &dek)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if s.now().Sub(fromMillis(created)) > life {
		return nil, ErrNotFound
	}
	var l Login
	if err := s.openRecord("logins", hash, created, data, dek, &l); err != nil {
		if s.sealer == nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	return &l, nil
}
