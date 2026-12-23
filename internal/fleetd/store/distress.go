package store

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// distressSchema holds the keys that the Windows side of hosts signs its
// reports with, and the last of those reports. claimed_at is the time that the
// newest report accepted with a key gives.
const distressSchema = `
CREATE TABLE IF NOT EXISTS reporting_keys (
	host_id    TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	thumbprint TEXT NOT NULL,
	public_key TEXT NOT NULL,
	bound_at   INTEGER NOT NULL,
	claimed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS reporting_keys_thumbprint ON reporting_keys(thumbprint);
CREATE TABLE IF NOT EXISTS distress (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	host_id    TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	at         INTEGER NOT NULL,
	claimed_at INTEGER NOT NULL,
	problem    TEXT NOT NULL,
	log        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS distress_host ON distress(host_id, id);
`

// Bounds on distress reports. A PC sends one every six hours.
const (
	maxDistress   = 10 // kept for each host
	distressEvery = time.Hour
	// How far the time that a report gives may be from the present.
	distressAhead = time.Hour
	distressOld   = 24 * time.Hour
)

// Why SaveDistress does not take a report.
var (
	ErrNotNewer = errors.New("a later report was taken already, or this one's time is off")
	ErrTooSoon  = errors.New("a report was taken not long ago")
)

// Distress is a report of a host's Windows side, when its distribution did
// not run.
type Distress struct {
	At      time.Time // when it came
	Claimed time.Time // when it was made, by the PC's clock
	Problem string
	Log     []string
}

// apart takes the reporting key out of what a machine says of itself. The key
// is kept in reporting_keys alone.
func apart(m api.Machine) (api.Machine, string) {
	key := m.ReportingKey
	m.ReportingKey = ""
	return m, key
}

// bindKey keeps the reporting key that a host gave, if it gave one. One that
// it gave before stays, unless replace is true: an enrollment replaces it.
func (s *Store) bindKey(ctx context.Context, t *sql.Tx, host, key string, replace bool) error {
	if key == "" {
		return nil
	}
	pub, err := release.ParsePublicKey(key)
	if err != nil {
		return nil //nolint:nilerr // as if it gave none
	}
	// A PC that enrolls again as another host goes on from the last report.
	query := `INSERT INTO reporting_keys (host_id, thumbprint, public_key, bound_at, claimed_at)
		VALUES (?1, ?2, ?3, ?4, COALESCE((SELECT MAX(claimed_at) FROM reporting_keys WHERE thumbprint = ?2), 0)) ON CONFLICT (host_id) DO `
	if replace {
		query += `UPDATE SET thumbprint = excluded.thumbprint, public_key = excluded.public_key, bound_at = excluded.bound_at,
			claimed_at = excluded.claimed_at WHERE thumbprint != excluded.thumbprint`
	} else {
		query += `NOTHING`
	}
	_, err = t.ExecContext(ctx, query, host, api.KeyThumbprint(pub), release.FormatPublicKey(pub), millis(s.now()))
	return err
}

// HostByReportingKey finds the active host that a reporting key belongs to: if
// a PC enrolled more than once, the last one.
func (s *Store) HostByReportingKey(ctx context.Context, pub *mldsa.PublicKey) (*Host, error) {
	return hostBy(ctx, s.conn(ctx), `state = 'active' AND id = (SELECT k.host_id FROM reporting_keys k JOIN hosts h ON h.id = k.host_id
		WHERE k.thumbprint = ? AND h.state = 'active' ORDER BY k.bound_at DESC, k.rowid DESC LIMIT 1)`, api.KeyThumbprint(pub))
}

// SaveDistress takes a report of a host that pub signed, and drops the oldest
// beyond maxDistress. Each report must give a later time than the last.
func (s *Store) SaveDistress(ctx context.Context, host string, pub *mldsa.PublicKey, d *Distress) error {
	now := s.now()
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := mustBeActive(ctx, t, host); err != nil {
			return err
		}
		var claimed, last int64
		err := t.QueryRowContext(ctx, `SELECT claimed_at, COALESCE((SELECT MAX(at) FROM distress WHERE host_id = ?1), 0)
			FROM reporting_keys WHERE host_id = ?1 AND thumbprint = ?2`, host, api.KeyThumbprint(pub)).Scan(&claimed, &last)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case millis(d.Claimed) <= claimed, d.Claimed.After(now.Add(distressAhead)), d.Claimed.Before(now.Add(-distressOld)):
			return ErrNotNewer
		case last != 0 && now.Sub(fromMillis(last)) < distressEvery:
			return ErrTooSoon
		}
		if _, err := t.ExecContext(ctx, `UPDATE reporting_keys SET claimed_at = ? WHERE thumbprint = ?`, millis(d.Claimed), api.KeyThumbprint(pub)); err != nil {
			return err
		}
		lines := d.Log
		if lines == nil {
			lines = []string{}
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO distress (host_id, at, claimed_at, problem, log) VALUES (?,?,?,?,?)`,
			host, millis(now), millis(d.Claimed), d.Problem, toJSON(lines)); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM distress WHERE host_id = ?1 AND id NOT IN
			(SELECT id FROM distress WHERE host_id = ?1 ORDER BY id DESC LIMIT ?2)`, host, maxDistress); err != nil {
			return err
		}
		return s.addEvents(ctx, t, host, now, []string{"Windows reported a problem: " + d.Problem})
	})
}

// Distresses returns the reports of a host's Windows side, newest first.
func (s *Store) Distresses(ctx context.Context, host string) ([]Distress, error) {
	var out []Distress
	err := each(ctx, s.conn(ctx), func(scan func(...any) error) error {
		var d Distress
		var at, claimed int64
		var lines string
		if err := scan(&at, &claimed, &d.Problem, &lines); err != nil {
			return err
		}
		d.At, d.Claimed = fromMillis(at), fromMillis(claimed)
		out = append(out, d)
		return json.Unmarshal([]byte(lines), &out[len(out)-1].Log)
	}, `SELECT at, claimed_at, problem, log FROM distress WHERE host_id = ? ORDER BY id DESC`, host)
	return out, err
}
