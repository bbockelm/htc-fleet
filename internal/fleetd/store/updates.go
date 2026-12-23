package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Rollout is how far an update of htc-zygote has come.
type Rollout struct {
	Digest    string
	Version   string
	LastOffer time.Time // zero if no host has been offered it
	StoppedAt time.Time // zero unless it is stopped
	Reason    string    // why it is stopped
}

// Rollout returns the record of an update, which is made if there is none.
func (s *Store) Rollout(ctx context.Context, digest, version string) (*Rollout, error) {
	r := &Rollout{Digest: digest, Version: version}
	err := s.tx(ctx, func(t *sql.Tx) error {
		res, err := t.ExecContext(ctx, `INSERT INTO updates (digest, version) VALUES (?,?) ON CONFLICT DO NOTHING`, digest, version)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return errors.Join(err, s.audit(ctx, t, Service, UpdateFound, "", "Version "+version+".", Fields{"Version": version, "Digest": digest}))
		}
		var last, stopped int64
		err = t.QueryRowContext(ctx, `SELECT last_offer, stopped_at, reason FROM updates WHERE digest = ?`, digest).
			Scan(&last, &stopped, &r.Reason)
		r.LastOffer, r.StoppedAt = fromMillis(last), fromMillis(stopped)
		return err
	})
	return r, err
}

// Offer records that hosts are offered an update. Unless last is zero, it is
// the time from which the next offer is counted.
func (s *Store) Offer(ctx context.Context, digest, version string, hosts []string, last time.Time) error {
	now := millis(s.now())
	return s.tx(ctx, func(t *sql.Tx) error {
		for _, id := range hosts {
			if _, err := t.ExecContext(ctx, `UPDATE hosts SET offered = ?, offered_at = ? WHERE id = ?`, digest, now, id); err != nil {
				return err
			}
			if err := s.audit(ctx, t, Service, UpdateOffered, id, "Version "+version+".", Fields{"Version": version, "Digest": digest}); err != nil {
				return err
			}
		}
		if last.IsZero() {
			return nil
		}
		_, err := t.ExecContext(ctx, `UPDATE updates SET last_offer = ? WHERE digest = ?`, millis(last), digest)
		return err
	})
}

// OfferNow offers an update to one active host that has yet to be offered
// it, as a person asked, without counting toward the turns of the others.
func (s *Store) OfferNow(ctx context.Context, a Actor, digest, version, id string) error {
	now := millis(s.now())
	f := Fields{"Version": version, "Digest": digest}
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET offered = ?, offered_at = ? WHERE id = ? AND state = 'active' AND offered != ?`,
			digest, now, id, digest); err != nil {
			return err
		}
		if err := s.audit(ctx, t, a, MachineUpdateNow, id, "Version "+version+".", f); err != nil {
			return err
		}
		return s.audit(ctx, t, Service, UpdateOffered, id, "Version "+version+".", f)
	})
}

// StopUpdate takes an update back from every host.
func (s *Store) StopUpdate(ctx context.Context, r *Rollout, reason string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE updates SET stopped_at = ?, reason = ? WHERE digest = ? AND stopped_at = 0`,
			millis(s.now()), reason, r.Digest); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE hosts SET offered = '', offered_at = 0 WHERE offered = ?`, r.Digest); err != nil {
			return err
		}
		return s.audit(ctx, t, Service, UpdateStopped, "", fmt.Sprintf("Version %s: %s", r.Version, reason),
			Fields{"Version": r.Version, "Digest": r.Digest, "Reason": reason})
	})
}

// ResumeUpdate lets an update be offered again, from the start.
func (s *Store) ResumeUpdate(ctx context.Context, a Actor, digest string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE updates SET stopped_at = 0, reason = '' WHERE digest = ? AND stopped_at != 0`, digest); err != nil {
			return err
		}
		var version string
		if err := t.QueryRowContext(ctx, `SELECT version FROM updates WHERE digest = ?`, digest).Scan(&version); err != nil {
			return err
		}
		return s.audit(ctx, t, a, UpdateResumed, "", "Version "+version+".", Fields{"Version": version, "Digest": digest})
	})
}
