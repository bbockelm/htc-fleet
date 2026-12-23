package store

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/secret"
)

// A machine joins in two steps. It registers its key, which makes it an OAuth
// client and gives it nothing. Then a person authorizes a request that the
// client made, or staff register the key, and that makes the host.

// Enrollment is a client's request to be authorized.
type Enrollment struct {
	Signature string // of the device code
	ClientID  string
	Machine   api.Machine // without ReportingKey
	SourceIP  string
	Status    oauth2.DeviceAuthorizeStatus // a person's answer
	Closed    bool                         // redeemed, or replaced by a later request
	CreatedAt time.Time
	ExpiresAt time.Time

	reportingKey string // that the machine gave, for Claim
}

// Open reports whether the request can still be answered.
func (e *Enrollment) Open(now time.Time) bool {
	return !e.Closed && now.Before(e.ExpiresAt) &&
		(e.Status == oauth2.DeviceAuthorizeStatusNew || e.Status == oauth2.DeviceAuthorizeStatusClaimed)
}

// EnrollLimits bound the open requests, and the clients that have no host.
type EnrollLimits struct {
	MaxPerSource int
	MaxTotal     int
}

// Source is where a request came from. Networks are what its address counts
// as, from the narrowest to the widest. Each may have twice as many requests
// as the one before.
type Source struct {
	Address  string
	Networks []string
}

// full reports whether a source has as many rows in a table as it may.
func (src *Source) full(ctx context.Context, t *sql.Tx, table, where string, perSource int, args ...any) (bool, error) {
	for _, network := range src.Networks {
		var n int
		//nolint:gosec // the table and the condition are constants of this package
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE `+where+` AND EXISTS
			(SELECT 1 FROM json_each(source_net) WHERE value = ?)`, append(args, network)...).Scan(&n); err != nil || n >= perSource {
			return true, err
		}
		perSource *= 2
	}
	return false, nil
}

// withoutHost is the condition on a client that it is a machine's and has no
// host. The client of people's command-line tools is no machine's.
const withoutHost = `NOT IN (SELECT client_id FROM hosts UNION ALL SELECT '` + api.PersonClientID + `')`

// clientsPerRequest is how many more clients without a host there may be than
// open requests. A client asks as soon as it has registered, and is forgotten
// after a day.
const clientsPerRequest = 4

// RegisterClient records a host's key as an OAuth client, if it is not one
// already. It returns ErrRevoked for the key of a revoked host.
func (s *Store) RegisterClient(ctx context.Context, pub *mldsa.PublicKey, src Source, lim EnrollLimits) (created time.Time, err error) {
	id := api.KeyThumbprint(pub)
	err = s.tx(ctx, func(t *sql.Tx) error {
		var at int64
		var state string
		err := t.QueryRowContext(ctx, `SELECT created_at, COALESCE((SELECT state FROM hosts WHERE client_id = clients.id), '') FROM clients WHERE id = ?`, id).
			Scan(&at, &state)
		if err == nil {
			created = fromMillis(at)
			if state == StateRevoked {
				return ErrRevoked
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if full, err := src.full(ctx, t, "clients", "id "+withoutHost, clientsPerRequest*lim.MaxPerSource); err != nil || full {
			return errors.Join(err, ErrTooMany)
		}
		// Past the limit for everyone, the oldest that asked for nothing go.
		if _, err := t.ExecContext(ctx, `DELETE FROM clients WHERE id IN (SELECT id FROM clients WHERE id `+withoutHost+`
			AND id NOT IN (SELECT client_id FROM device_codes) ORDER BY created_at DESC LIMIT -1 OFFSET ?)`, clientsPerRequest*lim.MaxTotal); err != nil {
			return err
		}
		created = s.now()
		return s.addClient(ctx, t, pub, src.Networks)
	})
	return created, err
}

func (s *Store) addClient(ctx context.Context, t *sql.Tx, pub *mldsa.PublicKey, networks []string) error {
	_, err := t.ExecContext(ctx, `INSERT INTO clients (id, public_key, source_net, created_at) VALUES (?,?,?,?) ON CONFLICT DO NOTHING`,
		api.KeyThumbprint(pub), pub.Bytes(), toJSON(networks), millis(s.now()))
	return err
}

// Ask records a client's request to be authorized, which add stores, and
// closes those it made before. If the client has a host already, the request
// needs no answer, and a list may have approved it. It returns the host, if
// there is one.
func (s *Store) Ask(ctx context.Context, clientID string, m api.Machine, src Source, lim EnrollLimits,
	add func(context.Context) (signature string, err error)) (*Host, error) {
	var h *Host
	err := s.InTx(ctx, func(ctx context.Context) error {
		t := s.current(ctx).root.t
		if _, err := t.ExecContext(ctx, `UPDATE device_codes SET closed = 1 WHERE client_id = ? AND closed = 0`, clientID); err != nil {
			return err
		}
		var err error
		if h, err = hostBy(ctx, t, `client_id = ?`, clientID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := s.recordContact(ctx, t, clientID, m, src); err != nil {
			return err
		}
		if h != nil {
			if err := s.bindKey(ctx, t, h.ID, m.ReportingKey, true); err != nil {
				return err
			}
		}
		if h == nil {
			if h, err = s.admitListed(ctx, t, clientID, m, src.Address); err != nil {
				return err
			}
		}
		if h == nil {
			open := undecided + " AND expires_at > ? AND client_id " + withoutHost
			var n int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_codes WHERE `+open, millis(s.now())).Scan(&n); err != nil || n >= lim.MaxTotal {
				return errors.Join(err, ErrTooMany)
			}
			if full, err := src.full(ctx, t, "device_codes", open, lim.MaxPerSource, millis(s.now())); err != nil || full {
				return errors.Join(err, ErrTooMany)
			}
		}
		signature, err := add(ctx)
		if err != nil {
			return err
		}
		if err := execOne(ctx, t, ErrNotFound, `UPDATE device_codes SET machine = ?, source_ip = ?, source_net = ? WHERE signature = ?`,
			toJSON(m), src.Address, toJSON(src.Networks), signature); err != nil {
			return err
		}
		if h != nil {
			return s.answerOpen(ctx, h)
		}
		return s.audit(ctx, t, Actor{Principal: "key:" + clientID, Name: "a machine nobody has authorized", Peer: src.Address}, EnrollmentStarted, "",
			"It called itself "+quote(m.Hostname)+".", Fields{"Hostname": m.Hostname})
	})
	return h, err
}

// answerOpen approves the open request of a client that has a host, also one
// that waits for staff: nobody need see its code, and its next poll gets it
// its tokens.
func (s *Store) answerOpen(ctx context.Context, h *Host) error {
	return s.decideOpen(ctx, h.Thumbprint, ApproveRequest)
}

// decideOpen records an answer to the open request of a client, if there is
// one.
func (s *Store) decideOpen(ctx context.Context, clientID string, answer func(oauth2.DeviceAuthorizeRequester)) error {
	var signature string
	err := s.conn(ctx).QueryRowContext(ctx, `SELECT signature FROM device_codes WHERE client_id = ? AND `+undecided, clientID).Scan(&signature)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	o := s.OAuth()
	r, err := o.GetDeviceCodeSession(ctx, signature, nil)
	if err != nil {
		return err
	}
	answer(r)
	return o.DecideDeviceCodeSession(ctx, signature, r)
}

// ApprovalEnds is until when staff may approve a host that waits for them, or
// zero if it does not wait.
func (h *Host) ApprovalEnds(lifetime time.Duration) time.Time {
	if h.State != StateAwaiting {
		return time.Time{}
	}
	return h.AskedAt.Add(lifetime)
}

// ApproveRequest marks a request as approved.
func ApproveRequest(r oauth2.DeviceAuthorizeRequester) {
	r.SetStatus(oauth2.DeviceAuthorizeStatusApproved)
	r.GrantScope(api.ScopeHost)
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// EnrollmentByUserCode finds the request with the signature of a user code.
func (s *Store) EnrollmentByUserCode(ctx context.Context, signature string) (*Enrollment, error) {
	var e Enrollment
	var machine string
	var created, expires int64
	err := s.conn(ctx).QueryRowContext(ctx, `SELECT signature, client_id, machine, source_ip, status, closed, created_at, expires_at
		FROM device_codes WHERE user_signature = ? AND client_id != ?`, signature, api.PersonClientID).Scan(&e.Signature, &e.ClientID, &machine, &e.SourceIP, &e.Status, &e.Closed, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	e.CreatedAt, e.ExpiresAt = fromMillis(created), fromMillis(expires)
	err = json.Unmarshal([]byte(machine), &e.Machine)
	e.Machine, e.reportingKey = apart(e.Machine)
	return &e, err
}

// maxAwaitingPerOwner bounds the claims one person may leave for staff.
const maxAwaitingPerOwner = 20

// Claim makes the machine that made a request a host that belongs to a.
// With no basis (BasisCode or BasisGrant) for approving it, it waits for
// staff. The caller records the answer to the request in the same
// transaction.
func (s *Store) Claim(ctx context.Context, a Actor, e *Enrollment, label, profile, basis string) (*Host, error) {
	return s.ClaimFor(ctx, a, e, label, profile, basis, Sponsor{})
}

// ClaimFor is Claim, for a machine that sp vouches for, or asks to; the zero
// Sponsor is none. With a basis the machine is approved, else it waits. It
// returns ErrNotMember if a may not ask sp.
func (s *Store) ClaimFor(ctx context.Context, a Actor, e *Enrollment, label, profile, basis string, sp Sponsor) (*Host, error) {
	if !sp.valid() {
		return nil, ErrInvalid
	}
	var h *Host
	err := s.tx(ctx, func(t *sql.Tx) error {
		if _, err := mayAsk(ctx, t, a.Principal, sp); err != nil {
			return err
		}
		state, event := StateActive, MachineAuthorized
		if basis == "" {
			state, event = StateAwaiting, MachineRequested
			var n int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM hosts WHERE state = 'awaiting' AND owner = ?`, a.Principal).Scan(&n); err != nil {
				return err
			}
			if n >= maxAwaitingPerOwner {
				return ErrTooMany
			}
		}
		m := e.Machine
		m.ReportingKey = e.reportingKey
		id, err := s.addHost(ctx, t, a, e.ClientID, label, profile, state, m, e.SourceIP)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE hosts SET sponsor_kind = ?, sponsor_id = ? WHERE id = ?`, sp.Kind, sp.ID, id); err != nil {
			return err
		}
		f := Fields{"Name": label, "Hostname": e.Machine.Hostname, "Address": e.SourceIP, "Key": e.ClientID, "Profile": profile, "Basis": basis}
		if !sp.IsZero() {
			f["Sponsor"], f["SponsorID"] = sp.Kind, sp.ID
		}
		if err := s.audit(ctx, t, a, event, id, "It called itself "+quote(e.Machine.Hostname)+", from "+e.SourceIP+".", f); err != nil {
			return err
		}
		h, err = hostBy(ctx, t, `id = ?`, id)
		if err != nil || state != StateActive {
			return err
		}
		return s.sponsored(ctx, t, a, h, sp)
	})
	return h, err
}

// RefuseEnrollment records that a turned a request down. The caller records
// the answer to the request in the same transaction.
func (s *Store) RefuseEnrollment(ctx context.Context, a Actor, e *Enrollment) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := s.turnedDown(ctx, t, e.ClientID); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineRefused, "", "It called itself "+quote(e.Machine.Hostname)+", from "+e.SourceIP+".",
			Fields{"Hostname": e.Machine.Hostname, "Address": e.SourceIP, "Key": e.ClientID})
	})
}

func (s *Store) addHost(ctx context.Context, t *sql.Tx, a Actor, clientID, label, profile, state string, m api.Machine, ip string) (string, error) {
	if _, err := hostBy(ctx, t, `client_id = ?`, clientID); !errors.Is(err, ErrNotFound) {
		return "", errors.Join(err, ErrTaken)
	}
	m, key := apart(m)
	for range 5 {
		id := secret.HostID()
		_, err := t.ExecContext(ctx, `INSERT INTO hosts (id, label, client_id, state, owner, owner_name, profile,
			machine, source_ip, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, id, label, clientID, state,
			a.Principal, a.Name, profile, toJSON(m), ip, millis(s.now()))
		if err == nil {
			return id, s.bindKey(ctx, t, id, key, true)
		}
		if !isUnique(err) {
			return id, err
		}
	}
	return "", errors.New("no free host id")
}

// Register adds a host by its public key, without a request from it.
func (s *Store) Register(ctx context.Context, a Actor, pub *mldsa.PublicKey, label, profile string) (*Host, error) {
	var h *Host
	err := s.InTx(ctx, func(ctx context.Context) error {
		t := s.current(ctx).root.t
		if err := s.addClient(ctx, t, pub, nil); err != nil {
			return err
		}
		key := api.KeyThumbprint(pub)
		id, err := s.addHost(ctx, t, a, key, label, profile, StateActive, api.Machine{}, "")
		if err != nil {
			return err
		}
		if err := s.audit(ctx, t, a, MachineRegistered, id, "Key "+key+".", Fields{"Name": label, "Key": key, "Profile": profile}); err != nil {
			return err
		}
		if h, err = hostBy(ctx, t, `id = ?`, id); err != nil {
			return err
		}
		return s.answerOpen(ctx, h)
	})
	return h, err
}
