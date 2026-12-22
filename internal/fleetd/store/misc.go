package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// Session is a signed-in browser.
type Session struct {
	Principal string
	Name      string
	Groups    []string // those that mattered at sign-in, as they were then
	CSRF      string
	CreatedAt time.Time
	SeenAt    time.Time // its last use, to the minute
}

// Sent is what the identity provider said at sign-in, kept only to show the
// person.
type Sent struct {
	Groups []string // all of them, as they were sent
	Claims []string // the names of the claims, not their values
	// IDToken says whether the ID token was absent, refused or read, and
	// IDTokenClaims names its claims if it was read.
	IDToken       string
	IDTokenClaims []string
	// GroupsFrom is "userinfo", "id_token", or empty if neither had groups.
	GroupsFrom string
	// Labels that tell people apart, and never identify anyone.
	Email, EPPN string
}

// sessionRecord is what is kept of a session, encrypted.
type sessionRecord struct {
	Principal     string   `json:"principal"`
	Name          string   `json:"name"`
	Groups        []string `json:"groups"`
	CSRF          string   `json:"csrf"`
	SentGroups    []string `json:"sent_groups"`
	Claims        []string `json:"claims"`
	IDToken       string   `json:"id_token"`
	IDTokenClaims []string `json:"id_token_claims"`
	GroupsFrom    string   `json:"groups_from"`
}

// CreateSession starts a session for a and returns its id, the cookie's value.
func (s *Store) CreateSession(ctx context.Context, a Actor, groups []string, sent Sent) (string, error) {
	id := secret.New()
	now := millis(s.now())
	if sent.Groups == nil {
		sent.Groups = []string{}
	}
	if sent.Claims == nil {
		sent.Claims = []string{}
	}
	hash := secret.Hash(id)
	data, dek, err := s.sealRecord("sessions", hash, now, sessionRecord{Principal: a.Principal, Name: a.Name, Groups: groups, CSRF: secret.New(),
		SentGroups: sent.Groups, Claims: sent.Claims, IDToken: sent.IDToken, IDTokenClaims: sent.IDTokenClaims, GroupsFrom: sent.GroupsFrom})
	if err != nil {
		return "", err
	}
	return id, s.tx(ctx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO sessions (id_hash, created_at, seen_at, data, data_dek) VALUES (?,?,?,?,?)`,
			hash, now, now, data, dek); err != nil {
			return err
		}
		if err := s.signedIn(ctx, t, a, sent, now); err != nil {
			return err
		}
		if err := signedInApps(ctx, t, a, groups, fromMillis(now)); err != nil {
			return err
		}
		return s.audit(ctx, t, a, SignedIn, "", "", Fields{"Groups": groups})
	})
}

// session reads the record of a session, or returns ErrNotFound. A row that
// does not open is ended: it is of no use to anybody.
func (s *Store) session(ctx context.Context, id string) (*sessionRecord, int64, int64, error) {
	return s.sessionByHash(ctx, secret.Hash(id))
}

func (s *Store) sessionByHash(ctx context.Context, hash string) (*sessionRecord, int64, int64, error) {
	var data, dek []byte
	var created, seen int64
	err := s.db.QueryRowContext(ctx, `SELECT created_at, seen_at, data, data_dek FROM sessions WHERE id_hash = ?`, hash).
		Scan(&created, &seen, &data, &dek)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, 0, err
	}
	var rec sessionRecord
	if err := s.openRecord("sessions", hash, created, data, dek, &rec); err != nil {
		if s.sealer == nil {
			return nil, 0, 0, err
		}
		return nil, 0, 0, errors.Join(ErrNotFound, s.endSession(ctx, hash))
	}
	return &rec, created, seen, nil
}

// Session returns the live session with an id, or ErrNotFound.
func (s *Store) Session(ctx context.Context, id string, idle, lifetime time.Duration) (*Session, error) {
	return s.SessionByHash(ctx, SessionHash(id), idle, lifetime)
}

// SessionHash is what is stored of a session's id. It names the session to
// what outlives the request, such as a command-line tool's access token, and
// is no use as a cookie.
func SessionHash(id string) string { return secret.Hash(id) }

// SessionByHash is Session for the session with a SessionHash.
func (s *Store) SessionByHash(ctx context.Context, hash string, idle, lifetime time.Duration) (*Session, error) {
	rec, created, seen, err := s.sessionByHash(ctx, hash)
	if err != nil {
		return nil, err
	}
	sess := &Session{Principal: rec.Principal, Name: rec.Name, Groups: rec.Groups, CSRF: rec.CSRF,
		CreatedAt: fromMillis(created), SeenAt: fromMillis(seen)}
	now := s.now()
	if now.Sub(sess.SeenAt) > idle || now.Sub(sess.CreatedAt) > lifetime {
		return nil, errors.Join(ErrNotFound, s.endSession(ctx, hash))
	}
	if now.Sub(sess.SeenAt) >= time.Minute {
		// Signing out or Prune may have ended it since it was read.
		if err := execOne(ctx, s.db, ErrNotFound, `UPDATE sessions SET seen_at = ? WHERE id_hash = ?`, millis(now), hash); err != nil {
			return nil, err
		}
		sess.SeenAt = fromMillis(millis(now))
	}
	return sess, nil
}

// SessionSent returns what the identity provider said when a session began,
// or ErrNotFound. It does not check that the session is live; Session does.
func (s *Store) SessionSent(ctx context.Context, id string) (*Sent, error) {
	rec, _, _, err := s.session(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Sent{Groups: rec.SentGroups, Claims: rec.Claims, IDToken: rec.IDToken, IDTokenClaims: rec.IDTokenClaims,
		GroupsFrom: rec.GroupsFrom}, nil
}

// SignOut ends a session because a asked for it.
func (s *Store) SignOut(ctx context.Context, a Actor, id string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrNotFound, `DELETE FROM sessions WHERE id_hash = ?`, secret.Hash(id)); err != nil {
			return err
		}
		return s.audit(ctx, t, a, SignedOut, "", "", nil)
	})
}

// EndSession forgets a session that has expired or is replaced.
func (s *Store) EndSession(ctx context.Context, id string) error {
	return s.endSession(ctx, secret.Hash(id))
}

func (s *Store) endSession(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash = ?`, hash)
	return err
}

// Configuration is the last commit that was accepted, as its files.
type Configuration struct {
	Commit string
	Files  map[string][]byte
	At     time.Time
}

// ReleaseName names the release with a digest.
type ReleaseName struct {
	Digest, Name, Version string
}

// SaveConfiguration replaces the configuration in force.
func (s *Store) SaveConfiguration(ctx context.Context, commit string, files map[string][]byte, releases []ReleaseName, detail string, f Fields) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO configuration (id, commit_id, files, at) VALUES (1,?,?,?)
			ON CONFLICT (id) DO UPDATE SET commit_id = excluded.commit_id, files = excluded.files, at = excluded.at`,
			commit, toJSON(files), millis(s.now())); err != nil {
			return err
		}
		for _, r := range releases {
			if _, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO releases (digest, name, version) VALUES (?,?,?)`,
				r.Digest, r.Name, r.Version); err != nil {
				return err
			}
		}
		return s.audit(ctx, t, Service, CommitAccepted, "", detail, f)
	})
}

// Configuration returns the configuration in force, or ErrNotFound.
func (s *Store) Configuration(ctx context.Context) (*Configuration, error) {
	var c Configuration
	var files string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT commit_id, files, at FROM configuration WHERE id = 1`).Scan(&c.Commit, &files, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.At = fromMillis(at)
	return &c, json.Unmarshal([]byte(files), &c.Files)
}

// ReleaseNames returns the name of every release ever accepted, by digest.
func (s *Store) ReleaseNames(ctx context.Context) (map[string]ReleaseName, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT digest, name, version FROM releases`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]ReleaseName{}
	for rows.Next() {
		var r ReleaseName
		if err := rows.Scan(&r.Digest, &r.Name, &r.Version); err != nil {
			return nil, err
		}
		out[r.Digest] = r
	}
	return out, rows.Err()
}
