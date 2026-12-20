package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/approvals"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// What is known of a key from its requests outlives the requests and the
// client, so that a person can be told when the key first appeared.

const (
	// keepContacts is how long that is after the last request, and how long
	// a list is kept after it expired.
	keepContacts = 180 * 24 * time.Hour
	// maxContacts is how many keys that nobody has approved are known.
	maxContacts = 20_000
	// maxNetworks is how many networks of one key are told apart.
	maxNetworks = 20
)

// unneeded is the condition on contacts that nothing else here is about. What
// is known of a key that a person turned down is kept.
const unneeded = `client_id ` + withoutHost + ` AND refused_at = 0 AND client_id NOT IN (SELECT client_id FROM device_codes)
	AND client_id NOT IN (SELECT client_id FROM approved_keys WHERE used_at = 0 AND withdrawn_at = 0)`

// network is what an address counts as when it is asked whether a machine
// moved: an IPv4 /24 or an IPv6 /64.
func network(address string) string {
	a, err := netip.ParseAddr(address)
	if err != nil {
		return address
	}
	a = a.Unmap().WithZone("")
	bits := 64
	if a.Is4() {
		bits = 24
	}
	return netip.PrefixFrom(a, bits).Masked().String()
}

// recordContact notes a request that a key signed.
func (s *Store) recordContact(ctx context.Context, t *sql.Tx, clientID string, m api.Machine, src Source) error {
	m, _ = apart(m)
	now, from := millis(s.now()), network(src.Address)
	var said, nets string
	err := t.QueryRowContext(ctx, `SELECT machine, networks FROM contacts WHERE client_id = ?`, clientID).Scan(&said, &nets)
	if errors.Is(err, sql.ErrNoRows) {
		if err := s.makeRoom(ctx, t); err != nil {
			return err
		}
		widest := src.Address
		if len(src.Networks) > 0 {
			widest = src.Networks[len(src.Networks)-1]
		}
		_, err = t.ExecContext(ctx, `INSERT INTO contacts (id, client_id, machine, first_at, first_ip, last_at, last_ip, requests, networks, source_net)
			VALUES (?,?,?,?,?,?,?,1,?,?)`, secret.ID("w-"), clientID, toJSON(m), now, src.Address, now, src.Address, toJSON([]string{from}), widest)
		return err
	}
	if err != nil {
		return err
	}
	var before api.Machine
	var networks []string
	if err := errors.Join(json.Unmarshal([]byte(said), &before), json.Unmarshal([]byte(nets), &networks)); err != nil {
		return err
	}
	if !slices.Contains(networks, from) && len(networks) < maxNetworks {
		networks = append(networks, from)
	}
	if _, err := t.ExecContext(ctx, `UPDATE contacts SET machine = ?, last_at = ?, last_ip = ?, requests = requests + 1, networks = ? WHERE client_id = ?`,
		toJSON(m), now, src.Address, toJSON(networks), clientID); err != nil || approvals.SameMachine(&before, &m) {
		return err
	}
	_, err = t.ExecContext(ctx, `UPDATE contacts SET changed_at = ?, before = ? WHERE client_id = ?`, now, said, clientID)
	return err
}

// makeRoom forgets a key if too many are known: of the network that has the
// most, the one that was silent for longest. A key with an open request, one
// that a person turned down and one on a list are kept.
func (s *Store) makeRoom(ctx context.Context, t *sql.Tx) error {
	var n int
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE client_id `+withoutHost).Scan(&n); err != nil || n < s.maxContacts {
		return err
	}
	idle := `client_id ` + withoutHost + ` AND refused_at = 0
		AND client_id NOT IN (SELECT client_id FROM approved_keys WHERE used_at = 0 AND withdrawn_at = 0)
		AND client_id NOT IN (SELECT client_id FROM device_codes WHERE ` + undecided + ` AND expires_at > ?)`
	now := millis(s.now())
	_, err := t.ExecContext(ctx, `DELETE FROM contacts WHERE id = (SELECT id FROM contacts WHERE `+idle+` AND source_net =
		(SELECT source_net FROM contacts WHERE `+idle+` GROUP BY source_net ORDER BY COUNT(*) DESC, source_net LIMIT 1) ORDER BY last_at, id LIMIT 1)`,
		now, now)
	return err
}

// turnedDown notes that a person turned a key down, also if nothing was known
// of it.
func (s *Store) turnedDown(ctx context.Context, t *sql.Tx, clientID string) error {
	now := millis(s.now())
	_, err := t.ExecContext(ctx, `INSERT INTO contacts (id, client_id, machine, first_at, first_ip, last_at, last_ip, requests, networks, source_net, refused_at)
		VALUES (?, ?, '{}', ?, '', ?, '', 0, '[]', '', ?) ON CONFLICT (client_id) DO UPDATE SET refused_at = excluded.refused_at`,
		secret.ID("w-"), clientID, now, now, now)
	return err
}

func (s *Store) contactsWhere(ctx context.Context, q querier, where string, args ...any) ([]*approvals.Contact, error) {
	open := `EXISTS (SELECT 1 FROM device_codes d WHERE d.client_id = contacts.client_id AND d.expires_at > ? AND ` + undecided + `)`
	rows, err := q.QueryContext(ctx, `SELECT id, client_id, machine, first_at, first_ip, last_at, last_ip, requests, json_array_length(networks),
		changed_at, before, refused_at, `+open+` FROM contacts WHERE `+where+` ORDER BY id`, //nolint:gosec // conditions of this package
		append([]any{millis(s.now())}, args...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*approvals.Contact
	for rows.Next() {
		c := &approvals.Contact{}
		var machine, before string
		var first, last, changed, refused int64
		if err := rows.Scan(&c.ID, &c.Thumbprint, &machine, &first, &c.FirstFrom, &last, &c.LastFrom, &c.Requests, &c.Networks,
			&changed, &before, &refused, &c.Open); err != nil {
			return nil, err
		}
		c.First, c.Last, c.Changed, c.Refused = fromMillis(first), fromMillis(last), fromMillis(changed), fromMillis(refused)
		if err := json.Unmarshal([]byte(machine), &c.Machine); err != nil {
			return nil, err
		}
		if before != "" {
			c.Before = &api.Machine{}
			if err := json.Unmarshal([]byte(before), c.Before); err != nil {
				return nil, err
			}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ContactOf returns what is known of a key from its requests.
func (s *Store) ContactOf(ctx context.Context, thumbprint string) (*approvals.Contact, error) {
	found, err := s.contactsWhere(ctx, s.conn(ctx), `client_id = ?`, thumbprint)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return found[0], nil
}
