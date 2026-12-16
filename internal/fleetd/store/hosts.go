package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/secret"
)

// States of a host.
const (
	StateAwaiting = "awaiting" // claimed, and waiting for staff
	StateActive   = "active"
	StateRevoked  = "revoked"
)

// Host is a machine in the fleet.
type Host struct {
	ID         string
	Label      string // what people call it; not unique
	PublicKey  []byte // raw
	Thumbprint string
	State      string
	Owner      string
	OwnerName  string
	Profile    string // "" for none
	Suspended  bool
	Machine    api.Machine // what the host last said about itself
	Status     *api.Status // its last report, or nil
	StatusAt   time.Time
	SeenAt     time.Time
	SourceIP   string
	Offered    string    // digest of the update it was last offered
	OfferedAt  time.Time // when it was
	CreatedAt  time.Time
	RevokedAt  time.Time
	Values     map[string]Value
}

// Value is a value set for one host.
type Value struct {
	Value   string
	ByStaff bool
	SetBy   string
	SetAt   time.Time
}

const hostColumns = `id, label, public_key, thumbprint, state, owner, owner_name, profile, suspended, machine, status,
	status_at, seen_at, source_ip, offered, offered_at, created_at, revoked_at`

func scanHost(scan func(...any) error) (*Host, error) {
	h := &Host{Values: map[string]Value{}}
	var pub []byte
	var machine, status string
	var statusAt, seen, offered, created, revoked int64
	if err := scan(&h.ID, &h.Label, &pub, &h.Thumbprint, &h.State, &h.Owner, &h.OwnerName, &h.Profile, &h.Suspended,
		&machine, &status, &statusAt, &seen, &h.SourceIP, &h.Offered, &offered, &created, &revoked); err != nil {
		return nil, err
	}
	h.PublicKey = pub
	h.StatusAt, h.SeenAt, h.CreatedAt, h.RevokedAt = fromMillis(statusAt), fromMillis(seen), fromMillis(created), fromMillis(revoked)
	h.OfferedAt = fromMillis(offered)
	if status != "" {
		h.Status = &api.Status{}
		if err := json.Unmarshal([]byte(status), h.Status); err != nil {
			return nil, err
		}
	}
	return h, json.Unmarshal([]byte(machine), &h.Machine)
}

// hostsWhere is the one place hosts are read. The values come with them, in
// the same transaction when q is one.
func hostsWhere(ctx context.Context, q querier, where string, args ...any) ([]*Host, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+hostColumns+` FROM hosts WHERE `+where+` ORDER BY label, id`, args...)
	if err != nil {
		return nil, err
	}
	var out []*Host
	byID := map[string]*Host{}
	for rows.Next() {
		h, err := scanHost(rows.Scan)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, h)
		byID[h.ID] = h
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(out) == 0 {
		return out, err
	}
	rows, err = q.QueryContext(ctx, `SELECT host_id, name, value, by_staff, set_by, set_at FROM host_values
		WHERE host_id IN (SELECT id FROM hosts WHERE `+where+`)`, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, name string
		var v Value
		var at int64
		if err := rows.Scan(&id, &name, &v.Value, &v.ByStaff, &v.SetBy, &at); err != nil {
			_ = rows.Close()
			return nil, err
		}
		v.SetAt = fromMillis(at)
		if h := byID[id]; h != nil {
			h.Values[name] = v
		}
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

func hostBy(ctx context.Context, q querier, where string, args ...any) (*Host, error) {
	hosts, err := hostsWhere(ctx, q, where, args...)
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, ErrNotFound
	}
	return hosts[0], nil
}

// Host finds a host by its id.
func (s *Store) Host(ctx context.Context, id string) (*Host, error) {
	return hostBy(ctx, s.db, `id = ?`, id)
}

// HostByThumbprint finds a host by its key.
func (s *Store) HostByThumbprint(ctx context.Context, thumb string) (*Host, error) {
	return hostBy(ctx, s.db, `thumbprint = ?`, thumb)
}

// Hosts returns every host.
func (s *Store) Hosts(ctx context.Context) ([]*Host, error) { return hostsWhere(ctx, s.db, `1 = 1`) }

// HostsOwnedBy returns one person's hosts.
func (s *Store) HostsOwnedBy(ctx context.Context, principal string) ([]*Host, error) {
	return hostsWhere(ctx, s.db, `owner = ?`, principal)
}

// HostsAwaiting returns the hosts that wait for staff.
func (s *Store) HostsAwaiting(ctx context.Context) ([]*Host, error) {
	return hostsWhere(ctx, s.db, `state = 'awaiting'`)
}

// Labels returns the names of the hosts with some ids.
func (s *Store) Labels(ctx context.Context, ids []string) (map[string]string, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, label FROM hosts WHERE id IN (SELECT value FROM json_each(?))`, toJSON(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, label string
		if err := rows.Scan(&id, &label); err != nil {
			return nil, err
		}
		out[id] = label
	}
	return out, rows.Err()
}

// Approve lets an awaiting host in.
func (s *Store) Approve(ctx context.Context, a Actor, id string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET state = 'active' WHERE id = ? AND state = 'awaiting'`, id); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineApproved, id, "", nil)
	})
}

// Deny turns an awaiting host down and forgets it.
func (s *Store) Deny(ctx context.Context, a Actor, id string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `id = ? AND state = 'awaiting'`, id)
		if errors.Is(err, ErrNotFound) {
			return ErrState
		}
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE enrollments SET denied = 1 WHERE thumbprint = ?`, h.Thumbprint); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM hosts WHERE id = ?`, id); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineDenied, id,
			fmt.Sprintf("It was %s, claimed by %s.", quote(h.Label), name(h.OwnerName, h.Owner)), Fields{"Name": h.Label, "Owner": h.Owner})
	})
}

// Revoke ends a host for good: its key is never accepted again.
func (s *Store) Revoke(ctx context.Context, a Actor, id string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET state = 'revoked', revoked_at = ? WHERE id = ? AND state = 'active'`,
			millis(s.now()), id); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineRevoked, id, "", nil)
	})
}

// SetLabel renames a host.
func (s *Store) SetLabel(ctx context.Context, a Actor, id, label string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET label = ? WHERE id = ? AND state != 'revoked'`, label, id); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineRenamed, id, "To "+quote(label)+".", Fields{"Name": label})
	})
}

// SetSuspended suspends a host or lets it run again.
func (s *Store) SetSuspended(ctx context.Context, a Actor, id string, suspended bool) error {
	event := MachineResumed
	if suspended {
		event = MachineSuspended
	}
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET suspended = ? WHERE id = ? AND state = 'active' AND suspended != ?`,
			suspended, id, suspended); err != nil {
			return err
		}
		return s.audit(ctx, t, a, event, id, "", nil)
	})
}

// SetProfile changes a host's profile and removes the named values with it.
func (s *Store) SetProfile(ctx context.Context, a Actor, id, profile string, remove []string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `id = ?`, id)
		if err != nil {
			return err
		}
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET profile = ? WHERE id = ? AND state != 'revoked'`, profile, id); err != nil {
			return err
		}
		detail := fmt.Sprintf("From %s to %s.", orNone(h.Profile), orNone(profile))
		for _, n := range remove {
			if _, err := t.ExecContext(ctx, `DELETE FROM host_values WHERE host_id = ? AND name = ?`, id, n); err != nil {
				return err
			}
			detail += " Removed the machine's own value of " + n + "."
		}
		return s.audit(ctx, t, a, MachineProfile, id, detail, Fields{"From": h.Profile, "To": profile, "Removed": remove})
	})
}

// SetValues sets a host's own values. A nil value removes one.
func (s *Store) SetValues(ctx context.Context, a Actor, id string, changes map[string]*string, byStaff bool) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `id = ? AND state != 'revoked'`, id)
		if errors.Is(err, ErrNotFound) {
			return ErrState
		}
		if err != nil {
			return err
		}
		var detail []string
		set, removed := map[string]string{}, []string{}
		names := make([]string, 0, len(changes))
		for n := range changes {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			old, had := h.Values[n]
			before := "unset"
			if had {
				before = quote(old.Value)
			}
			if v := changes[n]; v != nil {
				_, err = t.ExecContext(ctx, `INSERT INTO host_values (host_id, name, value, by_staff, set_by, set_at)
					VALUES (?,?,?,?,?,?) ON CONFLICT (host_id, name) DO UPDATE SET value = excluded.value,
					by_staff = excluded.by_staff, set_by = excluded.set_by, set_at = excluded.set_at`,
					id, n, *v, byStaff, name(a.Name, a.Principal), millis(s.now()))
				detail = append(detail, fmt.Sprintf("%s: %s to %s.", n, before, quote(*v)))
				set[n] = *v
			} else {
				_, err = t.ExecContext(ctx, `DELETE FROM host_values WHERE host_id = ? AND name = ?`, id, n)
				detail = append(detail, fmt.Sprintf("%s: %s to the default.", n, before))
				removed = append(removed, n)
			}
			if err != nil {
				return err
			}
		}
		return s.audit(ctx, t, a, MachineValues, id, strings.Join(detail, " "), Fields{"Set": set, "Removed": removed})
	})
}

func quote(s string) string { return strconv.Quote(s) }

func name(display, principal string) string {
	if display != "" {
		return display
	}
	return principal
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// IssueAccess returns a new access token for an active host, from an address.
func (s *Store) IssueAccess(ctx context.Context, id, ip string, ttl time.Duration) (string, error) {
	tok := secret.New()
	err := s.tx(ctx, func(t *sql.Tx) error {
		if err := mustBeActive(ctx, t, id); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `INSERT INTO access_tokens (hash, host_id, expires_at) VALUES (?,?,?)`,
			secret.Hash(tok), id, millis(s.now().Add(ttl)))
		if err != nil {
			return err
		}
		h, err := hostBy(ctx, t, `id = ?`, id)
		if err != nil || !h.SeenAt.IsZero() {
			return err
		}
		return s.audit(ctx, t, HostActor(h, ip), EnrollmentFinished, id, "", nil)
	})
	return tok, err
}

// HostActor is a host as the one who does something.
func HostActor(h *Host, ip string) Actor {
	return Actor{Principal: "machine:" + h.ID, Name: h.Label, Peer: ip}
}

func mustBeActive(ctx context.Context, t *sql.Tx, id string) error {
	var state string
	err := t.QueryRowContext(ctx, `SELECT state FROM hosts WHERE id = ?`, id).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case state == StateRevoked:
		return ErrRevoked
	case state != StateActive:
		return ErrState
	}
	return nil
}

// HostByAccess finds the host an access token was issued to. It returns
// ErrNotFound for a token that is unknown or expired, and ErrRevoked, with
// the host, if the host has been revoked since.
func (s *Store) HostByAccess(ctx context.Context, tok string) (*Host, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT host_id FROM access_tokens WHERE hash = ? AND expires_at > ?`,
		secret.Hash(tok), millis(s.now())).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	h, err := s.Host(ctx, id)
	if err != nil {
		return nil, err
	}
	if h.State == StateRevoked {
		return h, ErrRevoked
	}
	if h.State != StateActive {
		return nil, ErrNotFound
	}
	return h, nil
}

// seenEvery limits how often a host's last contact is written.
const seenEvery = 30 * time.Second

// Seen records that a host made contact from an address.
func (s *Store) Seen(ctx context.Context, h *Host, ip string) error {
	now := s.now()
	if now.Sub(h.SeenAt) < seenEvery && h.SourceIP == ip {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET seen_at = ?, source_ip = ? WHERE id = ?`, millis(now), ip, h.ID)
	return err
}

// maxEvents is how many events are kept for a host.
const maxEvents = 200

// HostEvent is something a host reported.
type HostEvent struct {
	At   time.Time
	Text string
}

// SaveStatus records a host's report, and the events that its difference
// from the one before amounts to.
func (s *Store) SaveStatus(ctx context.Context, id string, st *api.Status, events func(old *api.Status) []string) error {
	now := s.now()
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := mustBeActive(ctx, t, id); err != nil {
			return err
		}
		h, err := hostBy(ctx, t, `id = ?`, id)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE hosts SET status = ?, status_at = ?, seen_at = ?, machine = ? WHERE id = ?`,
			toJSON(st), millis(now), millis(now), toJSON(st.Machine), id); err != nil {
			return err
		}
		texts := events(h.Status)
		for _, text := range texts {
			if _, err := t.ExecContext(ctx, `INSERT INTO host_events (host_id, at, text) VALUES (?,?,?)`, id, millis(now), text); err != nil {
				return err
			}
		}
		if len(texts) == 0 {
			return nil
		}
		_, err = t.ExecContext(ctx, `DELETE FROM host_events WHERE host_id = ?1 AND id NOT IN
			(SELECT id FROM host_events WHERE host_id = ?1 ORDER BY id DESC LIMIT ?2)`, id, maxEvents)
		return err
	})
}

// Events returns a host's events, newest first.
func (s *Store) Events(ctx context.Context, id string, limit int) ([]HostEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, text FROM host_events WHERE host_id = ? ORDER BY id DESC LIMIT ?`, id, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []HostEvent
	for rows.Next() {
		var e HostEvent
		var at int64
		if err := rows.Scan(&at, &e.Text); err != nil {
			return nil, err
		}
		e.At = fromMillis(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// SaveDesired records what a host was last told to run.
func (s *Store) SaveDesired(ctx context.Context, id string, d *api.Desired) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO host_desired (host_id, desired) VALUES (?,?)
		ON CONFLICT (host_id) DO UPDATE SET desired = excluded.desired`, id, toJSON(d))
	return err
}

// LastDesired returns what a host was last told to run, or nil.
func (s *Store) LastDesired(ctx context.Context, id string) (*api.Desired, error) {
	var text string
	err := s.db.QueryRowContext(ctx, `SELECT desired FROM host_desired WHERE host_id = ?`, id).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d api.Desired
	return &d, json.Unmarshal([]byte(text), &d)
}

// PoolToken is the record of an IDTOKEN. The token itself is not kept.
type PoolToken struct {
	JTI      string
	Subject  string
	IssuedAt time.Time
	Expires  time.Time
}

// RecordPoolToken records a token before it is handed out to the host a. It
// fails if the host is not active.
func (s *Store) RecordPoolToken(ctx context.Context, a Actor, id string, p PoolToken) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := mustBeActive(ctx, t, id); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `INSERT INTO pool_tokens (jti, host_id, subject, issued_at, expires_at) VALUES (?,?,?,?,?)`,
			p.JTI, id, p.Subject, millis(p.IssuedAt), millis(p.Expires))
		if err != nil {
			return err
		}
		life := p.Expires.Sub(p.IssuedAt)
		return s.audit(ctx, t, a, TokenMinted, id, fmt.Sprintf("Token %s, for %s.", p.JTI, life),
			Fields{"Id": p.JTI, "Identity": p.Subject, "Lifetime": int64(life / time.Second), "Expires": p.Expires.Unix()})
	})
}

// LivePoolTokens returns a host's unexpired tokens, newest first.
func (s *Store) LivePoolTokens(ctx context.Context, id string) ([]PoolToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT jti, subject, issued_at, expires_at FROM pool_tokens
		WHERE host_id = ? AND expires_at > ? ORDER BY issued_at DESC, jti`, id, millis(s.now()))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PoolToken
	for rows.Next() {
		var p PoolToken
		var issued, expires int64
		if err := rows.Scan(&p.JTI, &p.Subject, &issued, &expires); err != nil {
			return nil, err
		}
		p.IssuedAt, p.Expires = fromMillis(issued), fromMillis(expires)
		out = append(out, p)
	}
	return out, rows.Err()
}
