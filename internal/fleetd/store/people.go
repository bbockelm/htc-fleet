package store

import (
	"context"
	"database/sql"
	"time"
)

// Person is someone who signed in, as the identity provider described them
// the last time. Only the principal identifies them: an address or an
// eduPersonPrincipalName may pass to somebody else, and names repeat.
type Person struct {
	Principal string
	Name      string
	Email     string
	EPPN      string
	FirstAt   time.Time
	LastAt    time.Time
}

// signedIn records a sign-in.
func (s *Store) signedIn(ctx context.Context, t *sql.Tx, a Actor, sent Sent) error {
	now := millis(s.now())
	_, err := t.ExecContext(ctx, `INSERT INTO people (principal, name, email, eppn, first_at, last_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT (principal) DO UPDATE SET name = excluded.name, email = excluded.email, eppn = excluded.eppn, last_at = excluded.last_at`,
		a.Principal, a.Name, sent.Email, sent.EPPN, now, now)
	return err
}

const personColumns = `principal, name, email, eppn, first_at, last_at`

func scanPeople(rows *sql.Rows, err error) ([]*Person, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*Person{}
	for rows.Next() {
		var p Person
		var first, last int64
		if err := rows.Scan(&p.Principal, &p.Name, &p.Email, &p.EPPN, &first, &last); err != nil {
			return nil, err
		}
		p.FirstAt, p.LastAt = fromMillis(first), fromMillis(last)
		out = append(out, &p)
	}
	return out, rows.Err()
}

// People returns those of the principals who signed in at some time.
func (s *Store) People(ctx context.Context, principals []string) (map[string]*Person, error) {
	out := map[string]*Person{}
	if len(principals) == 0 {
		return out, nil
	}
	found, err := scanPeople(s.read.QueryContext(ctx, `SELECT `+personColumns+` FROM people
		WHERE principal IN (SELECT value FROM json_each(?))`, toJSON(principals)))
	for _, p := range found {
		out[p.Principal] = p
	}
	return out, err
}

// FindPeople returns up to limit people whose name, address,
// eduPersonPrincipalName or principal contains text, those seen last first.
func (s *Store) FindPeople(ctx context.Context, text string, limit int) ([]*Person, error) {
	l := like(text)
	return scanPeople(s.read.QueryContext(ctx, `SELECT `+personColumns+` FROM people
		WHERE name LIKE ?1 ESCAPE '\' OR email LIKE ?1 ESCAPE '\' OR eppn LIKE ?1 ESCAPE '\' OR principal LIKE ?1 ESCAPE '\'
		ORDER BY last_at DESC, principal LIMIT ?2`, l, limit))
}
