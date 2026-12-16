package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/bbockelm/htc-zygote/internal/fleetd/trail"
)

// TrailLimits bound what machines' audit trails take up.
type TrailLimits struct {
	PerHost int64 // bytes
	Total   int64
}

// maxStreams is how many journals of one machine are followed at a time.
const maxStreams = 50

// TrailResult is what became of a batch.
type TrailResult struct {
	Next int64 // the number to go on with
	Kept int
	// Broken says where the trail was found to have been changed.
	Broken []string
	// Trimmed are the machines whose oldest records were removed.
	Trimmed []string
}

// TakeTrail keeps the records in a batch from a host that follow those before.
// clean is applied to what is shown of them, and not to the records.
func (s *Store) TakeTrail(ctx context.Context, id, stream string, first int64, lines []string, lim TrailLimits,
	clean func(string, int) string) (*TrailResult, error) {
	res := &TrailResult{}
	err := s.tx(ctx, func(t *sql.Tx) error {
		if err := mustBeActive(ctx, t, id); err != nil {
			return err
		}
		st := trail.NewState(stream)
		err := t.QueryRowContext(ctx, `SELECT next, last_hash, asked FROM trail_streams WHERE host_id = ? AND stream = ?`, id, stream).
			Scan(&st.Next, &st.LastHash, &st.Asked)
		if errors.Is(err, sql.ErrNoRows) {
			st, err = resumeTrail(ctx, t, id, stream)
		}
		if err != nil {
			return err
		}
		keep, repeats, err := st.Take(first, lines)
		if err != nil {
			return err
		}
		res.Next = st.Next
		if len(lines) == 0 {
			return nil
		}
		for _, r := range repeats {
			var raw string
			err := t.QueryRowContext(ctx, `SELECT raw FROM trail WHERE host_id = ? AND stream = ? AND seq = ?`, id, stream, r.Seq).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				continue // removed since, or never received
			}
			if err != nil {
				return err
			}
			if raw != r.Raw {
				res.Broken = append(res.Broken, fmt.Sprintf("Record %d came a second time with another content. The first is kept.", r.Seq))
			}
		}
		now := s.now()
		var bytes int64
		for i := range keep {
			r := &keep[i]
			at := r.Time
			if at.IsZero() || at.After(now) {
				at = now
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO trail (host_id, stream, seq, at, claimed_at, received_at, event, actor, target, outcome,
				detail, peer, problem, raw) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, stream, r.Seq, millis(at), millis(r.Time), millis(now),
				clean(r.Event, 100), clean(r.Actor, 200), clean(r.Target, 200), clean(r.Outcome, 20), clean(r.Detail, 2000), clean(r.Peer, 200),
				r.Problem, r.Raw); err != nil {
				return err
			}
			bytes += rowSize(len(r.Raw))
			if r.Broken() {
				res.Broken = append(res.Broken, fmt.Sprintf("Record %d: %s", r.Seq, r.Problem))
			}
		}
		res.Kept = len(keep)
		if _, err := t.ExecContext(ctx, `INSERT INTO trail_streams (host_id, stream, next, last_hash, asked, used_at) VALUES (?,?,?,?,?,?)
			ON CONFLICT (host_id, stream) DO UPDATE SET next = excluded.next, last_hash = excluded.last_hash, asked = excluded.asked,
			used_at = excluded.used_at`, id, stream, st.Next, st.LastHash, st.Asked, millis(now)); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM trail_streams WHERE host_id = ?1 AND stream NOT IN
			(SELECT stream FROM trail_streams WHERE host_id = ?1 ORDER BY used_at DESC, stream = ?2 DESC LIMIT ?3)`, id, stream, maxStreams); err != nil {
			return err
		}
		return s.limitTrail(ctx, t, id, bytes, lim, res)
	})
	return res, err
}

// resumeTrail is the state of a journal that is new, or that was left out of
// trail_streams because the host has sent so many.
func resumeTrail(ctx context.Context, t *sql.Tx, id, stream string) (trail.State, error) {
	var seq int64
	var raw string
	err := t.QueryRowContext(ctx, `SELECT seq, raw FROM trail WHERE host_id = ? AND stream = ? ORDER BY seq DESC LIMIT 1`, id, stream).Scan(&seq, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return trail.NewState(stream), nil
	}
	return trail.StateAfter(stream, seq, raw), err
}

// rowSize is about what a record takes up: the columns beside the record
// hold parts of it once more.
func rowSize(raw int) int64 { return int64(raw)*2 + 200 }

const rowSizeSQL = `(length(CAST(raw AS BLOB)) * 2 + 200)`

// limitTrail counts what was added for a host, and removes the oldest records
// where there are too many: the host's own, or, if all hosts together have
// too much, those of the host that has most.
func (s *Store) limitTrail(ctx context.Context, t *sql.Tx, id string, added int64, lim TrailLimits, res *TrailResult) error {
	if _, err := t.ExecContext(ctx, `INSERT INTO trail_usage (host_id, bytes) VALUES (?,?)
		ON CONFLICT (host_id) DO UPDATE SET bytes = bytes + excluded.bytes`, id, added); err != nil {
		return err
	}
	trim := func(host string, over int64) error {
		n, err := removeOldest(ctx, t, host, over)
		if err == nil && n > 0 {
			res.Trimmed = append(res.Trimmed, host)
		}
		return err
	}
	var used int64
	if err := t.QueryRowContext(ctx, `SELECT bytes FROM trail_usage WHERE host_id = ?`, id).Scan(&used); err != nil {
		return err
	}
	if used > lim.PerHost {
		if err := trim(id, used-lim.PerHost+lim.PerHost/20); err != nil {
			return err
		}
	}
	for range 10 {
		var total int64
		if err := t.QueryRowContext(ctx, `SELECT SUM(bytes) FROM trail_usage`).Scan(&total); err != nil || total <= lim.Total {
			return err
		}
		var host string
		if err := t.QueryRowContext(ctx, `SELECT host_id, bytes FROM trail_usage ORDER BY bytes DESC LIMIT 1`).Scan(&host, &used); err != nil {
			return err
		}
		if err := trim(host, min(total-lim.Total, used/10+1)); err != nil {
			return err
		}
	}
	return nil
}

// removeOldest removes a host's oldest records until that many bytes are
// free, and returns how many it removed.
func removeOldest(ctx context.Context, t *sql.Tx, host string, over int64) (int64, error) {
	rows, err := t.QueryContext(ctx, `SELECT id, `+rowSizeSQL+` FROM trail WHERE host_id = ? ORDER BY at, id`, host)
	if err != nil {
		return 0, err
	}
	var last []int64
	var freed int64
	for freed < over && rows.Next() {
		var id, size int64
		if err := rows.Scan(&id, &size); err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		last, freed = append(last, id), freed+size
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, id := range last {
		if _, err := t.ExecContext(ctx, `DELETE FROM trail WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	_, err = t.ExecContext(ctx, `UPDATE trail_usage SET bytes = MAX(bytes - ?, 0) WHERE host_id = ?`, freed, host)
	return int64(len(last)), err
}

// pruneTrail removes what arrived before a moment.
func pruneTrail(ctx context.Context, t *sql.Tx, before time.Time) error {
	if _, err := t.ExecContext(ctx, `UPDATE trail_usage SET bytes = MAX(0, bytes - old.size)
		FROM (SELECT host_id, SUM(`+rowSizeSQL+`) AS size FROM trail INDEXED BY trail_received WHERE received_at < ? GROUP BY host_id) AS old
		WHERE old.host_id = trail_usage.host_id`, millis(before)); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM trail WHERE received_at < ?`, millis(before))
	return err
}

// TrailStreams is how many journals came from a host, and when the last
// record arrived.
func (s *Store) TrailStreams(ctx context.Context, id string) (n int, last time.Time, err error) {
	var at int64
	err = s.read.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(used_at), 0) FROM trail_streams WHERE host_id = ?`, id).Scan(&n, &at)
	return n, fromMillis(at), err
}
