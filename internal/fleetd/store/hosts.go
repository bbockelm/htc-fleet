package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

// States of a host.
const (
	StateAwaiting = "awaiting" // claimed or unenrolled, and waiting for approval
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
	// AutoUpdate says that the owner lets a Mac install the packages of
	// updates itself.
	AutoUpdate bool
	Machine    api.Machine // what the host last said about itself
	Status     *api.Status // its last report, or nil
	StatusAt   time.Time
	SeenAt     time.Time
	SourceIP   string
	Offered    string    // digest of the update it was last offered
	OfferedAt  time.Time // when it was
	CreatedAt  time.Time
	RevokedAt  time.Time
	// Sponsor is the team or institution that vouched for the machine, or
	// that a machine waiting for approval asked to.
	Sponsor Sponsor
	// AskedAt is when the machine last began to wait for approval.
	AskedAt time.Time
	Values  map[string]Value
	// Distress is the last report of its Windows side, without its log, or
	// nil.
	Distress *Distress
	// Stopped says why the service stopped sending the release that the host
	// ran before, if it did and was told nothing to run in its place.
	Stopped string
}

// Value is a value set for one host.
type Value struct {
	Value   string
	ByStaff bool
	SetBy   string // a name to show
	SetAt   time.Time
	// SetByPrincipal is empty for a value set before it was recorded.
	SetByPrincipal string
}

const hostColumns = `id, label, (SELECT public_key FROM clients WHERE clients.id = client_id), client_id, state, owner, owner_name, profile, suspended, auto_update, machine, status,
	status_at, seen_at, source_ip, offered, offered_at, created_at, revoked_at, sponsor_kind, sponsor_id, asked_at,
	(SELECT json_group_array(json_object('name', name, 'value', value, 'by_staff', by_staff, 'by', set_by, 'at', set_at, 'principal', set_by_principal))
		FROM host_values WHERE host_id = hosts.id),
	COALESCE((SELECT json_object('at', at, 'claimed', claimed_at, 'problem', problem) FROM distress WHERE host_id = hosts.id ORDER BY id DESC LIMIT 1), ''),
	COALESCE((SELECT stopped FROM host_desired WHERE host_id = hosts.id), '')`

func scanHost(scan func(...any) error) (*Host, error) {
	h := &Host{Values: map[string]Value{}}
	var pub []byte
	var machine, status, values, distress string
	var statusAt, seen, offered, created, revoked, asked int64
	if err := scan(&h.ID, &h.Label, &pub, &h.Thumbprint, &h.State, &h.Owner, &h.OwnerName, &h.Profile, &h.Suspended, &h.AutoUpdate,
		&machine, &status, &statusAt, &seen, &h.SourceIP, &h.Offered, &offered, &created, &revoked, &h.Sponsor.Kind, &h.Sponsor.ID, &asked,
		&values, &distress, &h.Stopped); err != nil {
		return nil, err
	}
	h.AskedAt = fromMillis(max(asked, created))
	h.PublicKey = pub
	h.StatusAt, h.SeenAt, h.CreatedAt, h.RevokedAt = fromMillis(statusAt), fromMillis(seen), fromMillis(created), fromMillis(revoked)
	h.OfferedAt = fromMillis(offered)
	var set []struct {
		Name, Value string
		ByStaff     int    `json:"by_staff"`
		By          string `json:"by"`
		At          int64  `json:"at"`
		Principal   string `json:"principal"`
	}
	if err := json.Unmarshal([]byte(values), &set); err != nil {
		return nil, err
	}
	for _, v := range set {
		h.Values[v.Name] = Value{Value: v.Value, ByStaff: v.ByStaff != 0, SetBy: v.By, SetAt: fromMillis(v.At), SetByPrincipal: v.Principal}
	}
	if distress != "" {
		var d struct {
			At, Claimed int64
			Problem     string
		}
		if err := json.Unmarshal([]byte(distress), &d); err != nil {
			return nil, err
		}
		h.Distress = &Distress{At: fromMillis(d.At), Claimed: fromMillis(d.Claimed), Problem: d.Problem}
	}
	if status != "" {
		h.Status = &api.Status{}
		if err := json.Unmarshal([]byte(status), h.Status); err != nil {
			return nil, err
		}
	}
	return h, json.Unmarshal([]byte(machine), &h.Machine)
}

// hostsWhere is the one place hosts are read. The values come in the same
// statement, so that a host and its values are from one moment.
func hostsWhere(ctx context.Context, q querier, where string, args ...any) ([]*Host, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+hostColumns+` FROM hosts WHERE `+where+` ORDER BY label, id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Host
	for rows.Next() {
		h, err := scanHost(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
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
	return hostBy(ctx, s.conn(ctx), `id = ?`, id)
}

// HostByThumbprint finds a host by its key, which is to say by its OAuth
// client.
func (s *Store) HostByThumbprint(ctx context.Context, thumb string) (*Host, error) {
	return hostBy(ctx, s.conn(ctx), `client_id = ?`, thumb)
}

// Hosts returns every host.
func (s *Store) Hosts(ctx context.Context) ([]*Host, error) { return hostsWhere(ctx, s.db, `1 = 1`) }

// HostsOwnedBy returns one person's hosts.
func (s *Store) HostsOwnedBy(ctx context.Context, principal string) ([]*Host, error) {
	return hostsWhere(ctx, s.db, `owner = ?`, principal)
}

// HostsAwaiting returns the hosts that wait for approval, which may be
// given for lifetime after they began to wait.
func (s *Store) HostsAwaiting(ctx context.Context, lifetime time.Duration) ([]*Host, error) {
	return hostsWhere(ctx, s.db, `state = 'awaiting' AND `+askedAfter, millis(s.now().Add(-lifetime)))
}

// askedAfter is the condition that a host began to wait after a time.
const askedAfter = `MAX(created_at, asked_at) > ?`

// askedBefore is the condition that a host began to wait before a time.
const askedBefore = `MAX(created_at, asked_at) < ?`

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

// Deny turns an awaiting host down and forgets it, and its key with its
// tokens and requests.
func (s *Store) Deny(ctx context.Context, a Actor, id string) error {
	return s.deny(ctx, a, id, nil)
}

// DenyAsked is Deny by an approver of asked, which the machine must still
// ask.
func (s *Store) DenyAsked(ctx context.Context, a Actor, id string, asked Sponsor) error {
	return s.deny(ctx, a, id, &asked)
}

func (s *Store) deny(ctx context.Context, a Actor, id string, asked *Sponsor) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `id = ? AND state = 'awaiting'`, id)
		if errors.Is(err, ErrNotFound) {
			return ErrState
		}
		if err != nil {
			return err
		}
		if asked != nil && h.Sponsor != *asked {
			return ErrState
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM hosts WHERE id = ?`, id); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM clients WHERE id = ?`, h.Thumbprint); err != nil {
			return err
		}
		if err := s.turnedDown(ctx, t, h.Thumbprint); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineDenied, id,
			fmt.Sprintf("It was %s, claimed by %s.", quote(h.Label), name(h.OwnerName, h.Owner)), Fields{"Name": h.Label, "Owner": h.Owner})
	})
}

// Revoke ends a host for good: its key is never accepted again.
func (s *Store) Revoke(ctx context.Context, a Actor, id string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		state, _, err := stateOf(ctx, t, id)
		if err != nil {
			return err
		}
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET state = 'revoked', revoked_at = ? WHERE id = ? AND state IN ('active', 'awaiting')`,
			millis(s.now()), id); err != nil {
			return err
		}
		// What it did until now stays with its team.
		if err := s.endMachineTeam(ctx, t, a, millis(s.now()), id); err != nil {
			return err
		}
		detail := ""
		if state == StateAwaiting {
			detail = "It had yet to be approved."
		}
		return s.audit(ctx, t, a, MachineRevoked, id, detail, nil)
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

// SetAutoUpdate lets a host install the packages of updates itself, or stops
// it from doing so. With withdraw, the update that the host was offered is
// taken back, so that it waits for its turn in the rollout.
func (s *Store) SetAutoUpdate(ctx context.Context, a Actor, id string, on, withdraw bool) error {
	event := MachineAutoUpdateOff
	if on {
		event = MachineAutoUpdateOn
	}
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET auto_update = ? WHERE id = ? AND state = 'active' AND auto_update != ?`,
			on, id, on); err != nil {
			return err
		}
		if withdraw {
			if _, err := t.ExecContext(ctx, `UPDATE hosts SET offered = '', offered_at = 0 WHERE id = ?`, id); err != nil {
				return err
			}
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
				_, err = t.ExecContext(ctx, `INSERT INTO host_values (host_id, name, value, by_staff, set_by, set_at, set_by_principal)
					VALUES (?,?,?,?,?,?,?) ON CONFLICT (host_id, name) DO UPDATE SET value = excluded.value,
					by_staff = excluded.by_staff, set_by = excluded.set_by, set_at = excluded.set_at, set_by_principal = excluded.set_by_principal`,
					id, n, *v, byStaff, name(a.Name, a.Principal), millis(s.now()), a.Principal)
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

// Joined records that a host got an access token from an address, or made
// contact for the first time. Until staff approve a host it is not recorded as
// seen, so that it joins once they have.
func (s *Store) Joined(ctx context.Context, h *Host, ip string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		state, seen, err := stateOf(ctx, t, h.ID)
		switch {
		case err != nil:
			return err
		case state == StateRevoked:
			return ErrRevoked
		case state == StateAwaiting:
			return nil
		case state != StateActive:
			return ErrState
		}
		if seen == 0 {
			if err := s.audit(ctx, t, HostActor(h, ip), EnrollmentFinished, h.ID, "", nil); err != nil {
				return err
			}
			h.SeenAt = time.Time{} // so that it is written
		}
		return s.seen(ctx, t, h, ip)
	})
}

// Waiting records that a host that waits for staff has got its credentials.
func (s *Store) Waiting(ctx context.Context, h *Host, ip string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if state, _, err := stateOf(ctx, t, h.ID); err != nil || state != StateAwaiting {
			return errors.Join(err, ErrState)
		}
		// Once, however often it redeems a code meanwhile.
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE host_id = ? AND event = ?`, h.ID, EnrollmentAwaiting.Name).Scan(&n); err != nil || n > 0 {
			return err
		}
		return s.audit(ctx, t, HostActor(h, ip), EnrollmentAwaiting, h.ID, "Its owner is "+name(h.OwnerName, h.Owner)+".",
			Fields{"Owner": h.Owner})
	})
}

// HostActor is a host as the one who does something.
func HostActor(h *Host, ip string) Actor {
	return Actor{Principal: "machine:" + h.ID, Name: h.Label, Peer: ip}
}

func stateOf(ctx context.Context, t *sql.Tx, id string) (state string, seen int64, err error) {
	err = t.QueryRowContext(ctx, `SELECT state, seen_at FROM hosts WHERE id = ?`, id).Scan(&state, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, ErrNotFound
	}
	return state, seen, err
}

func mustBeActive(ctx context.Context, t *sql.Tx, id string) error {
	state, _, err := stateOf(ctx, t, id)
	if err != nil {
		return err
	}
	return activeState(state)
}

// activeState refuses a state other than active.
func activeState(state string) error {
	switch state {
	case StateActive:
		return nil
	case StateRevoked:
		return ErrRevoked
	}
	return ErrState
}

// seenEvery limits how often a host's last contact is written.
const seenEvery = 30 * time.Second

// Seen records that a host made contact from an address. The first contact of
// a host is that it joined.
func (s *Store) Seen(ctx context.Context, h *Host, ip string) error {
	switch {
	case h.State == StateAwaiting:
		return nil
	case h.SeenAt.IsZero():
		return s.Joined(ctx, h, ip)
	}
	return s.seen(ctx, s.conn(ctx), h, ip)
}

func (s *Store) seen(ctx context.Context, c conn, h *Host, ip string) error {
	now := s.now()
	if now.Sub(h.SeenAt) < seenEvery && h.SourceIP == ip {
		return nil
	}
	_, err := c.ExecContext(ctx, `UPDATE hosts SET seen_at = ?, source_ip = ? WHERE id = ?`, millis(now), ip, h.ID)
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
		m, key := apart(st.Machine)
		st.Machine = m
		// For a host that staff registered by its key, this is the first that
		// it says of itself.
		if err := s.bindKey(ctx, t, id, key, false); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE hosts SET status = ?, status_at = ?, seen_at = ?, machine = ? WHERE id = ?`,
			toJSON(st), millis(now), millis(now), toJSON(m), id); err != nil {
			return err
		}
		return s.addEvents(ctx, t, id, now, events(h.Status))
	})
}

// addEvents notes what happened to a host, and forgets the oldest beyond
// maxEvents.
func (s *Store) addEvents(ctx context.Context, t *sql.Tx, id string, at time.Time, texts []string) error {
	for _, text := range texts {
		if _, err := t.ExecContext(ctx, `INSERT INTO host_events (host_id, at, text) VALUES (?,?,?)`, id, millis(at), text); err != nil {
			return err
		}
	}
	if len(texts) == 0 {
		return nil
	}
	_, err := t.ExecContext(ctx, `DELETE FROM host_events WHERE host_id = ?1 AND id NOT IN
		(SELECT id FROM host_events WHERE host_id = ?1 ORDER BY id DESC LIMIT ?2)`, id, maxEvents)
	return err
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

// SaveDesired records what a host was last told to run, and the commit that
// was in force when it was first told that release with those values. A host
// that is told the same release with the same values again keeps the commit
// it had, also none: what hosts were told before commits were kept has none.
// stopped says why the host was told to stop the release it ran before, or is
// empty; it becomes the host's Stopped.
func (s *Store) SaveDesired(ctx context.Context, id string, d *api.Desired, commit, stopped string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		var text, was string
		err := t.QueryRowContext(ctx, `SELECT desired, commit_id FROM host_desired WHERE host_id = ?`, id).Scan(&text, &was)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			var old api.Desired
			if json.Unmarshal([]byte(text), &old) == nil && sameAssignment(&old, d) {
				commit = was
			}
		}
		_, err = t.ExecContext(ctx, `INSERT INTO host_desired (host_id, desired, commit_id, stopped) VALUES (?,?,?,?)
			ON CONFLICT (host_id) DO UPDATE SET desired = excluded.desired, commit_id = excluded.commit_id, stopped = excluded.stopped`,
			id, toJSON(d), commit, stopped)
		return err
	})
}

// sameAssignment reports whether two desired states run the same release with
// the same values.
func sameAssignment(a, b *api.Desired) bool {
	if (a.Release == nil) != (b.Release == nil) || a.Release != nil && a.Release.Digest() != b.Release.Digest() {
		return false
	}
	return maps.Equal(a.Values, b.Values)
}

// DesiredCommits returns, by host, the commit that assigned what the host was
// last told to run. It is empty if that is not known.
func (s *Store) DesiredCommits(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT host_id, commit_id FROM host_desired`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, commit string
		if err := rows.Scan(&id, &commit); err != nil {
			return nil, err
		}
		out[id] = commit
	}
	return out, rows.Err()
}

// DesiredCommit returns the commit that assigned what a host was last told to
// run, or "" if that is not known.
func (s *Store) DesiredCommit(ctx context.Context, id string) (string, error) {
	var commit string
	err := s.db.QueryRowContext(ctx, `SELECT commit_id FROM host_desired WHERE host_id = ?`, id).Scan(&commit)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return commit, err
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
