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
