// Package store keeps the service's state in one SQLite database. Secrets
// are stored only as hashes, and sessions and sign-ins in flight encrypted
// (see UseKeys). Every change that a person makes is written in the same
// transaction as its audit entry.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/seal"
	_ "modernc.org/sqlite" // the "sqlite" driver
)

// Errors that callers tell apart.
var (
	ErrNotFound = errors.New("not found")
	ErrRevoked  = errors.New("the host is revoked")
	ErrTooMany  = errors.New("too many open requests")
	ErrTaken    = errors.New("the machine's key is already registered")
	ErrState    = errors.New("the host is no longer in a state that allows this")
	ErrInvalid  = errors.New("the request is not valid")
	ErrTooLong  = errors.New("the appointment would last longer than allowed")
)

// Store is the database. Changes have one connection, so transactions are
// serialized. Long reads have others, so that they hold up nothing.
type Store struct {
	db      *sql.DB
	read    *sql.DB
	now     func() time.Time
	audited chan struct{}
	sealer  *seal.Sealer // nil if nothing is encrypted; set by UseKeys

	// Settings name the settings of the keys in UseKeys's errors.
	Settings KeySettings

	maxContacts int
	intake      *intakeStatements

	// appointmentLimit is how long an appointment may last; see
	// SetAppointmentLimit.
	appointmentLimit time.Duration

	// The sums of all time, of the days that are over.
	past   pastDays
	owners ownerTotals
	spans  spanTotals
}

// Times are milliseconds since the epoch; 0 is no time.
const schema = `
CREATE TABLE IF NOT EXISTS clients (
	id          TEXT PRIMARY KEY,
	public_key  BLOB NOT NULL,
	source_net  TEXT NOT NULL,
	created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS clients_created ON clients(created_at);
CREATE TABLE IF NOT EXISTS device_codes (
	signature      TEXT PRIMARY KEY,
	user_signature TEXT NOT NULL UNIQUE,
	client_id      TEXT NOT NULL REFERENCES clients(id) ON DELETE CASCADE,
	status         INTEGER NOT NULL,
	closed         INTEGER NOT NULL DEFAULT 0,
	claimed_by     TEXT NOT NULL DEFAULT '',
	machine        TEXT NOT NULL DEFAULT '{}',
	source_ip      TEXT NOT NULL DEFAULT '',
	source_net     TEXT NOT NULL DEFAULT '',
	created_at     INTEGER NOT NULL,
	expires_at     INTEGER NOT NULL,
	last_poll_at   INTEGER NOT NULL DEFAULT 0,
	poll_interval  INTEGER NOT NULL DEFAULT 0,
	slow_downs     INTEGER NOT NULL DEFAULT 0,
	request        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS device_codes_client ON device_codes(client_id);
CREATE INDEX IF NOT EXISTS device_codes_expires ON device_codes(expires_at);
CREATE TABLE IF NOT EXISTS hosts (
	id          TEXT PRIMARY KEY,
	label       TEXT NOT NULL,
	client_id   TEXT NOT NULL UNIQUE REFERENCES clients(id),
	state       TEXT NOT NULL,
	owner       TEXT NOT NULL,
	owner_name  TEXT NOT NULL,
	profile     TEXT NOT NULL,
	suspended   INTEGER NOT NULL DEFAULT 0,
	auto_update INTEGER NOT NULL DEFAULT 0,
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
CREATE TABLE IF NOT EXISTS contacts (
	id         TEXT PRIMARY KEY,
	client_id  TEXT NOT NULL UNIQUE,
	machine    TEXT NOT NULL,
	first_at   INTEGER NOT NULL,
	first_ip   TEXT NOT NULL,
	last_at    INTEGER NOT NULL,
	last_ip    TEXT NOT NULL,
	requests   INTEGER NOT NULL,
	networks   TEXT NOT NULL,
	source_net TEXT NOT NULL,
	changed_at INTEGER NOT NULL DEFAULT 0,
	before     TEXT NOT NULL DEFAULT '',
	refused_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS contacts_last ON contacts(last_at);
CREATE TABLE IF NOT EXISTS approval_lists (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	source     TEXT NOT NULL,
	profile    TEXT NOT NULL,
	digest     TEXT NOT NULL,
	by         TEXT NOT NULL,
	by_name    TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS approved_keys (
	list_id      TEXT NOT NULL REFERENCES approval_lists(id) ON DELETE CASCADE,
	client_id    TEXT NOT NULL,
	serial       TEXT NOT NULL,
	hostname     TEXT NOT NULL,
	label        TEXT NOT NULL,
	used_at      INTEGER NOT NULL DEFAULT 0,
	host_id      TEXT NOT NULL DEFAULT '',
	withdrawn_at INTEGER NOT NULL DEFAULT 0,
	moved_to     TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (list_id, client_id)
);
DROP INDEX IF EXISTS approved_keys_unused;
CREATE INDEX IF NOT EXISTS approved_keys_client ON approved_keys(client_id);
CREATE TABLE IF NOT EXISTS host_values (
	host_id  TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	name     TEXT NOT NULL,
	value    TEXT NOT NULL,
	by_staff INTEGER NOT NULL,
	set_by   TEXT NOT NULL,
	set_at   INTEGER NOT NULL,
	set_by_principal TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (host_id, name)
);
CREATE TABLE IF NOT EXISTS host_desired (
	host_id   TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	desired   TEXT NOT NULL,
	commit_id TEXT NOT NULL DEFAULT '',
	stopped   TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS host_events (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	host_id TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	at      INTEGER NOT NULL,
	text    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS host_events_host ON host_events(host_id, id);
CREATE TABLE IF NOT EXISTS access_tokens (
	signature  TEXT PRIMARY KEY,
	request_id TEXT NOT NULL,
	client_id  TEXT NOT NULL REFERENCES clients(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL,
	request    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS access_tokens_request ON access_tokens(request_id);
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
	created_at INTEGER NOT NULL,
	seen_at    INTEGER NOT NULL,
	data       BLOB NOT NULL,
	data_dek   BLOB
);
CREATE TABLE IF NOT EXISTS logins (
	state_hash TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	data       BLOB NOT NULL,
	data_dek   BLOB
);
CREATE INDEX IF NOT EXISTS logins_created ON logins(created_at);
CREATE TABLE IF NOT EXISTS secrets (
	name       TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	data       BLOB NOT NULL,
	data_dek   BLOB
);
CREATE TABLE IF NOT EXISTS kek_metadata (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	salt       BLOB NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS kek_check (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	created_at INTEGER NOT NULL,
	data       BLOB NOT NULL,
	data_dek   BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS db_kek_wraps (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	key_id     TEXT NOT NULL,
	version    INTEGER NOT NULL,
	salt       BLOB NOT NULL,
	nonce      BLOB NOT NULL,
	wrapped    BLOB NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS people (
	principal TEXT PRIMARY KEY,
	name      TEXT NOT NULL,
	email     TEXT NOT NULL,
	eppn      TEXT NOT NULL,
	first_at  INTEGER NOT NULL,
	last_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS people_last ON people(last_at);
CREATE TABLE IF NOT EXISTS enroll_grants (
	principal  TEXT PRIMARY KEY,
	by         TEXT NOT NULL,
	by_name    TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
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
	detail     TEXT NOT NULL,
	event      TEXT NOT NULL DEFAULT '',
	outcome    TEXT NOT NULL DEFAULT 'success',
	peer       TEXT NOT NULL DEFAULT '',
	fields     TEXT NOT NULL DEFAULT '',
	routine    INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS journaled (
	id     INTEGER PRIMARY KEY CHECK (id = 1),
	entry  INTEGER NOT NULL,
	stream TEXT NOT NULL,
	seq    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS trail (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	host_id     TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	stream      TEXT NOT NULL,
	seq         INTEGER NOT NULL,
	at          INTEGER NOT NULL,
	claimed_at  INTEGER NOT NULL,
	received_at INTEGER NOT NULL,
	event       TEXT NOT NULL,
	actor       TEXT NOT NULL,
	target      TEXT NOT NULL,
	outcome     TEXT NOT NULL,
	detail      TEXT NOT NULL,
	peer        TEXT NOT NULL,
	problem     TEXT NOT NULL,
	raw         TEXT NOT NULL,
	UNIQUE (host_id, stream, seq)
);
CREATE INDEX IF NOT EXISTS trail_at ON trail(at, id);
CREATE INDEX IF NOT EXISTS trail_host ON trail(host_id, at, id);
CREATE INDEX IF NOT EXISTS trail_received ON trail(received_at);
CREATE INDEX IF NOT EXISTS trail_event_at ON trail(event, at);
DROP INDEX IF EXISTS trail_event;
CREATE INDEX IF NOT EXISTS trail_host_event ON trail(host_id, event);
CREATE TRIGGER IF NOT EXISTS trail_no_update BEFORE UPDATE ON trail
	BEGIN SELECT RAISE(ABORT, 'audit trails are append-only'); END;
CREATE TABLE IF NOT EXISTS trail_streams (
	host_id   TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	stream    TEXT NOT NULL,
	next      INTEGER NOT NULL,
	last_hash TEXT NOT NULL,
	asked     INTEGER NOT NULL,
	used_at   INTEGER NOT NULL,
	PRIMARY KEY (host_id, stream)
);
CREATE TABLE IF NOT EXISTS trail_usage (
	host_id TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	bytes   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS activity_streams (
	host_id TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	stream  TEXT NOT NULL,
	next    INTEGER NOT NULL,
	used_at INTEGER NOT NULL,
	PRIMARY KEY (host_id, stream)
);
CREATE TABLE IF NOT EXISTS activity_intervals (
	host_id  TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	start_ms INTEGER NOT NULL,
	end_ms   INTEGER NOT NULL,
	state    TEXT NOT NULL,
	why      TEXT NOT NULL,
	PRIMARY KEY (host_id, start_ms)
);
CREATE INDEX IF NOT EXISTS activity_intervals_end ON activity_intervals(end_ms);
-- covered_to is the end of the intervals removed to keep within the limit:
-- the time before it is not taken again.
CREATE TABLE IF NOT EXISTS activity_usage (
	host_id    TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	intervals  INTEGER NOT NULL,
	covered_to INTEGER NOT NULL DEFAULT 0
);
-- The largest counts of each source for an hour, which activity_hourly sums.
CREATE TABLE IF NOT EXISTS activity_sources (
	host_id    TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	hour_ms    INTEGER NOT NULL,
	source     TEXT NOT NULL,
	cpu_core_s INTEGER NOT NULL,
	gpu_s      INTEGER NOT NULL,
	jobs_done  INTEGER NOT NULL,
	jobs_cut   INTEGER NOT NULL,
	bytes_in   INTEGER NOT NULL,
	bytes_out  INTEGER NOT NULL,
	PRIMARY KEY (host_id, hour_ms, source)
);
CREATE INDEX IF NOT EXISTS activity_sources_at ON activity_sources(hour_ms);
CREATE TABLE IF NOT EXISTS activity_hourly (
	host_id     TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	hour_ms     INTEGER NOT NULL,
	working_ms  INTEGER NOT NULL DEFAULT 0,
	paused_ms   INTEGER NOT NULL DEFAULT 0,
	problem_ms  INTEGER NOT NULL DEFAULT 0,
	updating_ms INTEGER NOT NULL DEFAULT 0,
	owner_ms    INTEGER NOT NULL DEFAULT 0,
	ready_ms    INTEGER NOT NULL DEFAULT 0,
	cpu_core_s  INTEGER NOT NULL DEFAULT 0,
	gpu_s       INTEGER NOT NULL DEFAULT 0,
	jobs_done   INTEGER NOT NULL DEFAULT 0,
	jobs_cut    INTEGER NOT NULL DEFAULT 0,
	bytes_in    INTEGER NOT NULL DEFAULT 0,
	bytes_out   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (host_id, hour_ms)
);
CREATE INDEX IF NOT EXISTS activity_hourly_at ON activity_hourly(hour_ms);
-- The jobs that ended on each machine, each run once. start_ms is 0 where it
-- is not known.
CREATE TABLE IF NOT EXISTS activity_jobs (
	host_id  TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	end_ms   INTEGER NOT NULL,
	ap       TEXT NOT NULL,
	job_id   TEXT NOT NULL,
	start_ms INTEGER NOT NULL,
	project  TEXT NOT NULL,
	ended    TEXT NOT NULL,
	PRIMARY KEY (host_id, end_ms, ap, job_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS activity_jobs_end ON activity_jobs(end_ms);
-- Kept for good, also once the machine is gone. owner is emptied when the
-- person is forgotten.
CREATE TABLE IF NOT EXISTS activity_daily (
	host_id     TEXT NOT NULL,
	day_ms      INTEGER NOT NULL,
	owner       TEXT NOT NULL,
	working_ms  INTEGER NOT NULL DEFAULT 0,
	paused_ms   INTEGER NOT NULL DEFAULT 0,
	problem_ms  INTEGER NOT NULL DEFAULT 0,
	updating_ms INTEGER NOT NULL DEFAULT 0,
	owner_ms    INTEGER NOT NULL DEFAULT 0,
	ready_ms    INTEGER NOT NULL DEFAULT 0,
	cpu_core_s  INTEGER NOT NULL DEFAULT 0,
	gpu_s       INTEGER NOT NULL DEFAULT 0,
	jobs_done   INTEGER NOT NULL DEFAULT 0,
	jobs_cut    INTEGER NOT NULL DEFAULT 0,
	bytes_in    INTEGER NOT NULL DEFAULT 0,
	bytes_out   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (host_id, day_ms)
);
CREATE INDEX IF NOT EXISTS activity_daily_at ON activity_daily(day_ms);
CREATE INDEX IF NOT EXISTS activity_daily_owner ON activity_daily(owner, day_ms);
-- Holds all that the leaderboard sums.
DROP INDEX IF EXISTS activity_daily_sums;
CREATE INDEX IF NOT EXISTS activity_daily_board ON activity_daily(host_id, day_ms, working_ms, ready_ms, cpu_core_s, gpu_s, jobs_done);
-- How people appear on the leaderboard of people. public, only with shown,
-- puts the name on the public leaderboard too. hidden is no longer used; it
-- stays for earlier versions, which read it.
CREATE TABLE IF NOT EXISTS leaderboard_names (
	principal    TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	shown        INTEGER NOT NULL DEFAULT 0,
	public       INTEGER NOT NULL DEFAULT 0,
	hidden       INTEGER NOT NULL DEFAULT 0,
	updated_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS audit_host ON audit(host_id, id);
CREATE INDEX IF NOT EXISTS audit_at ON audit(at, id);
CREATE INDEX IF NOT EXISTS audit_event ON audit(event, id);
CREATE TRIGGER IF NOT EXISTS audit_no_update BEFORE UPDATE ON audit
	BEGIN SELECT RAISE(ABORT, 'the audit log is append-only'); END;
CREATE TRIGGER IF NOT EXISTS audit_keep BEFORE DELETE ON audit WHEN OLD.routine = 0
	BEGIN SELECT RAISE(ABORT, 'the audit log is append-only'); END;
`

// addedColumns are those that tables of an earlier version lack.
var addedColumns = []struct{ table, column string }{
	{"host_values", "set_by_principal TEXT NOT NULL DEFAULT ''"},
	// Wrappings made before there were versions are of none.
	{"db_kek_wraps", "version INTEGER NOT NULL DEFAULT 0"},
	// The commit that assigned what a host was told is not known for what
	// it was told before.
	{"host_desired", "commit_id TEXT NOT NULL DEFAULT ''"},
	// Nothing was stopped for a reason before there was one.
	{"host_desired", "stopped TEXT NOT NULL DEFAULT ''"},
	// Nobody chose the public leaderboard before there was one.
	{"leaderboard_names", "public INTEGER NOT NULL DEFAULT 0"},
	// Nor to let a Mac update itself.
	{"hosts", "auto_update INTEGER NOT NULL DEFAULT 0"},
	// Staff approved every machine before teams and institutions could, and
	// a machine waited from when it was claimed.
	{"hosts", "sponsor_kind TEXT NOT NULL DEFAULT ''"},
	{"hosts", "sponsor_id TEXT NOT NULL DEFAULT ''"},
	{"hosts", "asked_at INTEGER NOT NULL DEFAULT 0"},
	// Admins were for good; SetAppointmentLimit gives them an end.
	{"institution_admins", "ends_at INTEGER NOT NULL DEFAULT 0"},
}

// wipeHook, when set, runs before each step of wiping the sessions of an
// earlier version, and may make it fail. Tests use it. Nil in production.
var wipeHook func(step string) error

func migrate(ctx context.Context, db *sql.DB) error {
	// Sessions of an earlier version kept everything in plain columns.
	// They are dropped, and their people sign in again. The drop and the
	// note that their space must still be wiped are one change, and the note
	// goes only when the wipe is done, so a wipe cut short is done at the
	// next start.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS pending_wipe (id INTEGER PRIMARY KEY CHECK (id = 1))`); err != nil {
		return err
	}
	var old int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = 'principal'`).Scan(&old); err != nil {
		return err
	}
	if old > 0 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE sessions; INSERT OR IGNORE INTO pending_wipe (id) VALUES (1)`); err != nil {
			return errors.Join(fmt.Errorf("removing the sessions of an earlier version: %w", err), tx.Rollback())
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("removing the sessions of an earlier version: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, teamSchema); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, distressSchema); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, appSchema); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, sponsorSchema); err != nil {
		return err
	}
	if err := addPersonClient(ctx, db); err != nil {
		return err
	}
	if err := wipe(ctx, db); err != nil {
		return fmt.Errorf("wiping the sessions of an earlier version: %w", err)
	}
	for _, c := range addedColumns {
		name, _, _ := strings.Cut(c.column, " ")
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+c.table+" ADD COLUMN "+c.column); err != nil {
			return err
		}
	}
	return nil
}

// wipe clears what is left of rows that were dropped, if pending_wipe says
// so. With secure_delete their pages were zeroed; VACUUM rewrites the file
// without them, and the checkpoint empties the WAL, which held them too.
func wipe(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_wipe`).Scan(&n); err != nil || n == 0 {
		return err
	}
	step := func(name string) error {
		if wipeHook != nil {
			return wipeHook(name)
		}
		return nil
	}
	if err := step("vacuum"); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
		return err
	}
	checkpoint := func() error {
		if err := step("checkpoint"); err != nil {
			return err
		}
		var busy, frames, done int
		if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done); err != nil {
			return err
		}
		if busy != 0 {
			return errors.New("the WAL could not be emptied; is another copy running?")
		}
		return nil
	}
	if err := checkpoint(); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM pending_wipe`); err != nil {
		return err
	}
	return checkpoint()
}

// FileName is what the database is called in the data directory.
const FileName = "fleet.db"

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
	// What is deleted is overwritten with zeros. A change takes the write lock
	// when it begins: one that took it at its first write, after reading,
	// would fail at once if another process had written in between.
	db, err := connect(path, 1, "immediate", "busy_timeout(10000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)", "secure_delete(1)")
	if err != nil {
		return nil, err
	}
	if err := migrate(context.Background(), db); err != nil {
		return nil, errors.Join(fmt.Errorf("creating the tables in %s: %w", path, err), db.Close())
	}
	read, err := connect(path, 4, "", "busy_timeout(10000)", "query_only(1)")
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	intake, err := prepareIntake(context.Background(), db)
	if err != nil {
		return nil, errors.Join(err, read.Close(), db.Close())
	}
	return &Store{db: db, read: read, now: now, audited: make(chan struct{}, 1), maxContacts: maxContacts, intake: intake}, nil
}

// connect opens path. txlock is how a transaction begins, if not the
// default.
func connect(path string, conns int, txlock string, pragmas ...string) (*sql.DB, error) {
	q := url.Values{"_pragma": pragmas}
	if txlock != "" {
		q.Set("_txlock", txlock)
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	db.SetMaxOpenConns(conns)
	return db, nil
}

// Close closes the database.
func (s *Store) Close() error { return errors.Join(s.read.Close(), s.db.Close()) }

// Audited gets a signal after a change that may have added to the audit log.
func (s *Store) Audited() <-chan struct{} { return s.audited }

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

// execOne runs a change that must touch one row, and returns otherwise if it
// touched none.
func execOne(ctx context.Context, t conn, otherwise error, query string, args ...any) error {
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

// Lifetimes are how long Prune keeps things.
type Lifetimes struct {
	SessionIdle, Session, Approval time.Duration
	RoutineAudit, Trail            time.Duration
	// Activity is how long machines' intervals and hours are kept. Their
	// days are kept for good.
	Activity time.Duration
	// People is how long the names of a person who has not signed in are
	// kept, unless a host or a grant is about them. They are kept at least
	// as long as a session lasts.
	People time.Duration
	// Login is how long a sign-in in flight lasts.
	Login time.Duration
	// AppIdle is how long an app's grant lasts without use.
	AppIdle time.Duration
}

// keepRequests is how long a request is kept after it expired, and a client
// that never asked for anything.
const keepRequests = 24 * time.Hour

// Prune deletes what has expired.
func (s *Store) Prune(ctx context.Context, keep Lifetimes) error {
	now := s.now()
	var forgotten []string
	err := s.tx(ctx, func(t *sql.Tx) error {
		if err := s.auditLapsed(ctx, t, now, keep); err != nil {
			return err
		}
		if err := pruneTrail(ctx, t, now.Add(-keep.Trail)); err != nil {
			return err
		}
		if keep.Activity > 0 {
			if err := pruneActivity(ctx, t, now.Add(-keep.Activity)); err != nil {
				return err
			}
		}
		for _, q := range []struct {
			query string
			at    time.Time
		}{
			// A request is kept for a day so that its host can be told that
			// it expired, and so that its code is not shown again soon.
			{`DELETE FROM device_codes WHERE expires_at < ?`, now.Add(-keepRequests)},
			{`DELETE FROM hosts WHERE state = 'awaiting' AND ` + askedBefore, now.Add(-keep.Approval)},
			{`DELETE FROM access_tokens WHERE expires_at < ?`, now},
			{`DELETE FROM app_tokens WHERE expires_at < ?`, now},
			{`DELETE FROM used_assertions WHERE expires_at < ?`, now},
			{`DELETE FROM clients WHERE created_at < ? AND id ` + withoutHost + ` AND id NOT IN (SELECT client_id FROM device_codes)`,
				now.Add(-keepRequests)},
			{`DELETE FROM approval_lists WHERE expires_at < ?`, now.Add(-keepContacts)},
			{`DELETE FROM contacts WHERE last_at < ? AND ` + unneeded, now.Add(-keepContacts)},
			{`DELETE FROM pool_tokens WHERE expires_at < ?`, now.Add(-90 * 24 * time.Hour)},
			{`DELETE FROM sessions WHERE seen_at < ?`, now.Add(-keep.SessionIdle)},
			{`DELETE FROM enroll_grants WHERE expires_at != 0 AND expires_at < ?`, now.Add(-keepGrants)},
			{`DELETE FROM sessions WHERE created_at < ?`, now.Add(-keep.Session)},
			{`DELETE FROM logins WHERE created_at < ?`, now.Add(-keep.Login)},
			{`DELETE FROM team_requests WHERE asked_at < ?`, now.Add(-RequestLifetime)},
			{`DELETE FROM institution_requests WHERE asked_at < ?`, now.Add(-RequestLifetime)},
			{`DELETE FROM asks WHERE at < ?`, now.Add(-24 * time.Hour)},
			// What the journal does not have yet stays.
			{`DELETE FROM audit WHERE routine = 1 AND at < ? AND id <= (SELECT COALESCE(MAX(entry), 0) FROM journaled)`, now.Add(-keep.RoutineAudit)},
		} {
			if _, err := t.ExecContext(ctx, q.query, millis(q.at)); err != nil {
				return err
			}
		}
		if err := s.pruneAppGrants(ctx, t, now, keep.AppIdle); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM app_tokens WHERE request_id NOT IN (SELECT request_id FROM app_grants)`); err != nil {
			return err
		}
		// After what is about them.
		var err error
		forgotten, err = forgetPeople(ctx, t, now.Add(-max(keep.People, keep.Session)))
		return err
	})
	if err == nil {
		s.past.note(forgotten...)
	}
	return err
}

// forgetPeople deletes the people who have not signed in since before and
// whom nothing needs, their names on the leaderboard, and the owner of their
// machines' days, and returns those machines. The audit log keeps the
// principal. A session's principal is encrypted, but each sign-in sets
// last_at, so somebody with a session signed in within Lifetimes.Session.
func forgetPeople(ctx context.Context, t *sql.Tx, before time.Time) (hosts []string, err error) {
	rows, err := t.QueryContext(ctx, `DELETE FROM people WHERE last_at < ? AND principal NOT IN (SELECT owner FROM hosts)
		AND principal NOT IN (SELECT principal FROM enroll_grants)
		AND principal NOT IN (SELECT by FROM enroll_grants)
		AND principal NOT IN (SELECT principal FROM team_members)
		AND principal NOT IN (SELECT principal FROM team_requests)
		AND principal NOT IN (SELECT principal FROM app_grants)
		AND principal NOT IN (SELECT value FROM institution_admins WHERE kind = 'person') RETURNING principal`, millis(before))
	if err != nil {
		return nil, err
	}
	var gone []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		gone = append(gone, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, p := range gone {
		days, err := t.QueryContext(ctx, `UPDATE activity_daily SET owner = '' WHERE owner = ? RETURNING host_id`, p)
		if err != nil {
			return nil, err
		}
		for days.Next() {
			var h string
			if err := days.Scan(&h); err != nil {
				return nil, errors.Join(err, days.Close())
			}
			if !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
		if err := errors.Join(days.Err(), days.Close()); err != nil {
			return nil, err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM leaderboard_names WHERE principal = ?`, p); err != nil {
			return nil, err
		}
	}
	return hosts, nil
}

// auditLapsed notes the requests and claims that Prune is about to delete.
func (s *Store) auditLapsed(ctx context.Context, t *sql.Tx, now time.Time, keep Lifetimes) error {
	for _, q := range []struct {
		event  Event
		query  string
		before time.Time
	}{
		// A command-line tool's request is no machine's, and lapses unrecorded.
		{EnrollmentLapsed, `SELECT '', json_extract(machine, '$.hostname'), source_ip FROM device_codes WHERE ` + undecided + ` AND expires_at < ?
			AND client_id ` + withoutHost + ` ORDER BY created_at`, now.Add(-keepRequests)},
		{MachineLapsed, `SELECT id, label, source_ip FROM hosts WHERE state = 'awaiting' AND ` + askedBefore + ` ORDER BY id`, now.Add(-keep.Approval)},
	} {
		rows, err := t.QueryContext(ctx, q.query, millis(q.before))
		if err != nil {
			return err
		}
		var lapsed [][3]string
		for rows.Next() {
			// A value that is missing is empty: a row that cannot be read must
			// not keep everything else from being pruned.
			var n [3]sql.NullString
			if err := rows.Scan(&n[0], &n[1], &n[2]); err != nil {
				return errors.Join(err, rows.Close())
			}
			lapsed = append(lapsed, [3]string{n[0].String, n[1].String, n[2].String})
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, l := range lapsed {
			if err := s.audit(ctx, t, Service, q.event, l[0], "It was "+quote(l[1])+", from "+l[2]+".", Fields{"Name": l[1], "Address": l[2]}); err != nil {
				return err
			}
		}
	}
	return nil
}
