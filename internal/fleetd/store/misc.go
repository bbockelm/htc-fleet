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
	idToken := toJSON(struct {
		State  string   `json:"state"`
		Claims []string `json:"claims"`
	}{sent.IDToken, sent.IDTokenClaims})
	return id, s.tx(ctx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO sessions (id_hash, principal, name, groups, csrf, created_at, seen_at, sent_groups, claims,
			id_token, groups_from) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, secret.Hash(id), a.Principal, a.Name, toJSON(groups), secret.New(), now, now,
			toJSON(sent.Groups), toJSON(sent.Claims), idToken, sent.GroupsFrom); err != nil {
			return err
		}
		if err := s.signedIn(ctx, t, a, sent); err != nil {
			return err
		}
		return s.audit(ctx, t, a, SignedIn, "", "", Fields{"Groups": groups})
	})
}

// Session returns the live session with an id, or ErrNotFound.
func (s *Store) Session(ctx context.Context, id string, idle, lifetime time.Duration) (*Session, error) {
	var sess Session
	var groups string
	var created, seen int64
	err := s.db.QueryRowContext(ctx, `SELECT principal, name, groups, csrf, created_at, seen_at FROM sessions WHERE id_hash = ?`,
		secret.Hash(id)).Scan(&sess.Principal, &sess.Name, &groups, &sess.CSRF, &created, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sess.CreatedAt, sess.SeenAt = fromMillis(created), fromMillis(seen)
	now := s.now()
	if now.Sub(sess.SeenAt) > idle || now.Sub(sess.CreatedAt) > lifetime {
		return nil, errors.Join(ErrNotFound, s.EndSession(ctx, id))
	}
	if now.Sub(sess.SeenAt) >= time.Minute {
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET seen_at = ? WHERE id_hash = ?`, millis(now), secret.Hash(id)); err != nil {
			return nil, err
		}
		sess.SeenAt = fromMillis(millis(now))
	}
	return &sess, json.Unmarshal([]byte(groups), &sess.Groups)
}

// SessionSent returns what the identity provider said when a session began:
// nil for a session that began before it was recorded, or ErrNotFound. It
// does not check that the session is live; Session does.
func (s *Store) SessionSent(ctx context.Context, id string) (*Sent, error) {
	var sentGroups, claims, idToken, groupsFrom string
	err := s.read.QueryRowContext(ctx, `SELECT sent_groups, claims, id_token, groups_from FROM sessions WHERE id_hash = ?`,
		secret.Hash(id)).Scan(&sentGroups, &claims, &idToken, &groupsFrom)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil || sentGroups == "" || claims == "" {
		return nil, err
	}
	sent := &Sent{GroupsFrom: groupsFrom}
	if err := errors.Join(json.Unmarshal([]byte(sentGroups), &sent.Groups), json.Unmarshal([]byte(claims), &sent.Claims)); err != nil {
		return nil, err
	}
	if idToken != "" {
		var t struct {
			State  string   `json:"state"`
			Claims []string `json:"claims"`
		}
		if err := json.Unmarshal([]byte(idToken), &t); err != nil {
			return nil, err
		}
		sent.IDToken, sent.IDTokenClaims = t.State, t.Claims
	}
	return sent, nil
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
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash = ?`, secret.Hash(id))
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
