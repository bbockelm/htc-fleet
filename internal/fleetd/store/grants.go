package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Grant lets one person add machines without approval, as the members of
// enroll_groups may. It never makes anybody staff.
type Grant struct {
	Principal string
	By        Actor // the member of staff who granted it
	CreatedAt time.Time
	ExpiresAt time.Time // zero if it does not expire
}

// Live reports whether the grant is in force at t.
func (g *Grant) Live(t time.Time) bool { return g.ExpiresAt.IsZero() || t.Before(g.ExpiresAt) }

// keepGrants is how long a grant that expired is still listed.
const keepGrants = 30 * 24 * time.Hour

func scanGrants(rows *sql.Rows, err error) ([]*Grant, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*Grant{}
	for rows.Next() {
		var g Grant
		var created, expires int64
		if err := rows.Scan(&g.Principal, &g.By.Principal, &g.By.Name, &created, &expires); err != nil {
			return nil, err
		}
		g.CreatedAt, g.ExpiresAt = fromMillis(created), fromMillis(expires)
		out = append(out, &g)
	}
	return out, rows.Err()
}

const grantColumns = `principal, by, by_name, created_at, expires_at`

// Grants returns all grants, those that expired lately too, newest first.
func (s *Store) Grants(ctx context.Context) ([]*Grant, error) {
	return scanGrants(s.read.QueryContext(ctx, `SELECT `+grantColumns+` FROM enroll_grants ORDER BY created_at DESC, principal`))
}

// GrantOf returns the grant in force for a principal, or ErrNotFound.
func (s *Store) GrantOf(ctx context.Context, principal string) (*Grant, error) {
	found, err := scanGrants(s.read.QueryContext(ctx, `SELECT `+grantColumns+` FROM enroll_grants WHERE principal = ?
		AND (expires_at = 0 OR expires_at > ?)`, principal, millis(s.now())))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return found[0], nil
}

// GrantEnroll lets a person who signed in at some time add machines without
// approval, until expires if that is not zero. It replaces a grant they had.
// It returns ErrNotFound if nobody with that principal signed in.
func (s *Store) GrantEnroll(ctx context.Context, a Actor, principal string, expires time.Time) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		var who string
		err := t.QueryRowContext(ctx, `SELECT name FROM people WHERE principal = ?`, principal).Scan(&who)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var was sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT expires_at FROM enroll_grants WHERE principal = ?`, principal).Scan(&was); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO enroll_grants (principal, by, by_name, created_at, expires_at) VALUES (?,?,?,?,?)
			ON CONFLICT (principal) DO UPDATE SET by = excluded.by, by_name = excluded.by_name, created_at = excluded.created_at,
			expires_at = excluded.expires_at`, principal, a.Principal, a.Name, millis(s.now()), millis(expires)); err != nil {
			return err
		}
		event, f := EnrollGranted, Fields{"Person": principal, "Name": who, "Expires": "never"}
		if !expires.IsZero() {
			f["Expires"] = expires.UTC()
		}
		text := fmt.Sprintf("%s (%s) may add machines without approval%s.", quote(who), principal, until(expires))
		if was.Valid {
			// A grant that ended and was not yet pruned changes too.
			prev := time.Time{}
			if was.Int64 != 0 {
				prev = fromMillis(was.Int64)
			}
			event, f["Previous"] = EnrollGrantChanged, "never"
			if !prev.IsZero() {
				f["Previous"] = prev.UTC()
			}
			text = fmt.Sprintf("%s (%s) may add machines without approval%s (before:%s).", quote(who), principal, until(expires), until(prev))
		}
		return s.audit(ctx, t, a, event, "", text, f)
	})
}

// WithdrawGrant ends a person's grant, or returns ErrNotFound if they have
// none.
func (s *Store) WithdrawGrant(ctx context.Context, a Actor, principal string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrNotFound, `DELETE FROM enroll_grants WHERE principal = ?`, principal); err != nil {
			return err
		}
		var who string
		if err := t.QueryRowContext(ctx, `SELECT name FROM people WHERE principal = ?`, principal).Scan(&who); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return s.audit(ctx, t, a, EnrollGrantWithdrawn, "", fmt.Sprintf("%s (%s) may no longer add machines without approval.", quote(who), principal),
			Fields{"Person": principal, "Name": who})
	})
}

// until says when a grant ends, if it does.
func until(t time.Time) string {
	if t.IsZero() {
		return " with no end"
	}
	return " until " + t.UTC().Format(time.RFC3339)
}
