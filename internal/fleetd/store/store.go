// Package store keeps the service's state in one SQLite database. Secrets
// are stored only as hashes. Every change that a person makes is written in
// the same transaction as its audit entry.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" driver
)

// Errors that callers tell apart.
var (
	ErrNotFound = errors.New("not found")
	ErrRevoked  = errors.New("the host is revoked")
	ErrTooMany  = errors.New("too many open requests")
	ErrReplay   = errors.New("already used")
	ErrTaken    = errors.New("the machine's key is already registered")
	ErrExpired  = errors.New("expired")
	ErrState    = errors.New("the host is no longer in a state that allows this")
)

// Store is the database. It has one connection, so transactions are
// serialized.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Times are milliseconds since the epoch; 0 is no time.
const schema = `
CREATE TABLE IF NOT EXISTS enrollments (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	device_hash   TEXT NOT NULL UNIQUE,
	user_code     TEXT NOT NULL UNIQUE,
	public_key    BLOB NOT NULL,
	thumbprint    TEXT NOT NULL,
	machine       TEXT NOT NULL,
	source_ip     TEXT NOT NULL,
	source_net    TEXT NOT NULL,
	denied        INTEGER NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL,
	expires_at    INTEGER NOT NULL,
	poll_seconds  INTEGER NOT NULL,
	last_poll_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS enrollments_thumbprint ON enrollments(thumbprint);
CREATE INDEX IF NOT EXISTS enrollments_expires ON enrollments(expires_at);
CREATE TABLE IF NOT EXISTS hosts (
	id          TEXT PRIMARY KEY,
	label       TEXT NOT NULL,
	public_key  BLOB NOT NULL,
	thumbprint  TEXT NOT NULL UNIQUE,
	state       TEXT NOT NULL,
	owner       TEXT NOT NULL,
	owner_name  TEXT NOT NULL,
	profile     TEXT NOT NULL,
	suspended   INTEGER NOT NULL DEFAULT 0,
	machine     TEXT NOT NULL DEFAULT '{}',
	status      TEXT NOT NULL DEFAULT '',
	status_at   INTEGER NOT NULL DEFAULT 0,
	seen_at     INTEGER NOT NULL DEFAULT 0,
	source_ip   TEXT NOT NULL DEFAULT '',
	offered     TEXT NOT NULL DEFAULT '',
	offered_at  INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL,
	revoked_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS hosts_owner ON hosts(owner);
CREATE TABLE IF NOT EXISTS host_values (
	host_id  TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	name     TEXT NOT NULL,
	value    TEXT NOT NULL,
	by_staff INTEGER NOT NULL,
	set_by   TEXT NOT NULL,
	set_at   INTEGER NOT NULL,
	PRIMARY KEY (host_id, name)
);
CREATE TABLE IF NOT EXISTS host_desired (
	host_id TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	desired TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS host_events (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	host_id TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	at      INTEGER NOT NULL,
	text    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS host_events_host ON host_events(host_id, id);
CREATE TABLE IF NOT EXISTS access_tokens (
	hash       TEXT PRIMARY KEY,
	host_id    TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS used_assertions (
	hash       TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pool_tokens (
	jti        TEXT PRIMARY KEY,
	host_id    TEXT NOT NULL,
	subject    TEXT NOT NULL,
	issued_at  INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS pool_tokens_host ON pool_tokens(host_id, issued_at);
CREATE TABLE IF NOT EXISTS sessions (
	id_hash    TEXT PRIMARY KEY,
	principal  TEXT NOT NULL,
	name       TEXT NOT NULL,
	groups     TEXT NOT NULL,
	csrf       TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	seen_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS configuration (
	id      INTEGER PRIMARY KEY CHECK (id = 1),
	commit_id TEXT NOT NULL,
	files   TEXT NOT NULL,
	at      INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS releases (
	digest  TEXT PRIMARY KEY,
	name    TEXT NOT NULL,
	version TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS updates (
	digest     TEXT PRIMARY KEY,
	version    TEXT NOT NULL,
	last_offer INTEGER NOT NULL DEFAULT 0,
	stopped_at INTEGER NOT NULL DEFAULT 0,
	reason     TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS audit (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	at         INTEGER NOT NULL,
	actor      TEXT NOT NULL,
	actor_name TEXT NOT NULL,
	action     TEXT NOT NULL,
	host_id    TEXT NOT NULL,
	detail     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS audit_host ON audit(host_id, id);
CREATE TRIGGER IF NOT EXISTS audit_no_update BEFORE UPDATE ON audit
	BEGIN SELECT RAISE(ABORT, 'the audit log is append-only'); END;
CREATE TRIGGER IF NOT EXISTS audit_no_delete BEFORE DELETE ON audit
	BEGIN SELECT RAISE(ABORT, 'the audit log is append-only'); END;
`

// Open opens the database at path, creating it if needed, readable by this
// user only.
func Open(path string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // in the configured data directory
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	q := url.Values{"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"}}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), schema); err != nil {
		return nil, errors.Join(fmt.Errorf("creating the tables in %s: %w", path, err), db.Close())
	}
	return &Store{db: db, now: now}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping reports whether the database answers.
func (s *Store) Ping(ctx context.Context) error {
	var n int
	return s.db.QueryRowContext(ctx, `SELECT 1`).Scan(&n)
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMillis(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.UnixMilli(n)
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(t); err != nil {
		_ = t.Rollback()
		return err
	}
	return t.Commit()
}

// execOne runs a change that must touch one row, and returns otherwise if it
// touched none.
func execOne(ctx context.Context, t *sql.Tx, otherwise error, query string, args ...any) error {
	res, err := t.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, otherwise)
	}
	return nil
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs, maps and slices are stored
	}
	return string(b)
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// Actor is who made a change.
type Actor struct {
	Principal string
	Name      string
}

// Service is the actor for what the service does by itself.
var Service = Actor{Principal: "service", Name: "this service"}

// AuditEntry is one line of the audit log.
type AuditEntry struct {
	ID     int64
	At     time.Time
	Actor  Actor
	Action string
	HostID string
	Detail string
}

func (s *Store) audit(ctx context.Context, t *sql.Tx, a Actor, action, hostID, detail string) error {
	_, err := t.ExecContext(ctx, `INSERT INTO audit (at, actor, actor_name, action, host_id, detail) VALUES (?,?,?,?,?,?)`,
		millis(s.now()), a.Principal, a.Name, action, hostID, detail)
	return err
}

// Audit adds an entry for something that changes nothing else here.
func (s *Store) Audit(ctx context.Context, a Actor, action, hostID, detail string) error {
	return s.tx(ctx, func(t *sql.Tx) error { return s.audit(ctx, t, a, action, hostID, detail) })
}

// AuditLog returns up to limit entries, newest first, older than the entry
// before (0 for the newest), and for one host unless hostID is empty.
func (s *Store) AuditLog(ctx context.Context, hostID string, before int64, limit int) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, at, actor, actor_name, action, host_id, detail FROM audit
		WHERE (?1 = '' OR host_id = ?1) AND (?2 = 0 OR id < ?2) ORDER BY id DESC LIMIT ?3`, hostID, before, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.Actor.Principal, &e.Actor.Name, &e.Action, &e.HostID, &e.Detail); err != nil {
			return nil, err
		}
		e.At = fromMillis(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Prune deletes what has expired.
func (s *Store) Prune(ctx context.Context, sessionIdle, sessionLifetime, approvalLifetime time.Duration) error {
	now := s.now()
	return s.tx(ctx, func(t *sql.Tx) error {
		for _, q := range []struct {
			query string
			at    time.Time
		}{
			// A request is kept for a day so that its host can be told that
			// it expired.
			{`DELETE FROM enrollments WHERE expires_at < ?`, now.Add(-24 * time.Hour)},
			{`DELETE FROM hosts WHERE state = 'awaiting' AND created_at < ?`, now.Add(-approvalLifetime)},
			{`DELETE FROM access_tokens WHERE expires_at < ?`, now},
			{`DELETE FROM used_assertions WHERE expires_at < ?`, now},
			{`DELETE FROM pool_tokens WHERE expires_at < ?`, now.Add(-90 * 24 * time.Hour)},
			{`DELETE FROM sessions WHERE seen_at < ?`, now.Add(-sessionIdle)},
			{`DELETE FROM sessions WHERE created_at < ?`, now.Add(-sessionLifetime)},
		} {
			if _, err := t.ExecContext(ctx, q.query, millis(q.at)); err != nil {
				return err
			}
		}
		return nil
	})
}

// LastAudit returns the detail of the newest entry with an action, or "".
func (s *Store) LastAudit(ctx context.Context, action string) (string, error) {
	var detail string
	err := s.db.QueryRowContext(ctx, `SELECT detail FROM audit WHERE action = ? ORDER BY id DESC LIMIT 1`, action).Scan(&detail)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return detail, err
}
