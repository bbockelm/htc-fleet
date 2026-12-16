package store

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/secret"
)

// Enrollment is a machine's request to join.
type Enrollment struct {
	ID          int64
	UserCode    string
	PublicKey   []byte // raw
	Thumbprint  string
	Machine     api.Machine
	SourceIP    string
	Denied      bool
	CreatedAt   time.Time
	ExpiresAt   time.Time
	PollSeconds int
	lastPoll    time.Time
}

// EnrollLimits bound the open requests.
type EnrollLimits struct {
	CodeLifetime     time.Duration
	ApprovalLifetime time.Duration
	MaxPerSource     int
	MaxTotal         int
	PollSeconds      int
}

// Enroll records a request and returns it with its device code. sourceNet
// groups the addresses that count as one source.
func (s *Store) Enroll(ctx context.Context, pub *mldsa.PublicKey, m api.Machine, sourceIP, sourceNet string, lim EnrollLimits) (*Enrollment, string, error) {
	now := s.now()
	device := secret.New()
	e := &Enrollment{PublicKey: pub.Bytes(), Thumbprint: api.KeyThumbprint(pub), Machine: m, SourceIP: sourceIP,
		CreatedAt: now, ExpiresAt: now.Add(lim.CodeLifetime), PollSeconds: lim.PollSeconds}
	err := s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `thumbprint = ?`, e.Thumbprint)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			return err
		case h.State == StateRevoked:
			return ErrRevoked
		case h.State == StateAwaiting:
			// Someone has claimed this machine and staff have not answered.
			e.ExpiresAt = h.CreatedAt.Add(lim.ApprovalLifetime)
		}
		var total, source int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(source_net = ?), 0) FROM enrollments
			WHERE denied = 0 AND expires_at > ? AND thumbprint NOT IN (SELECT thumbprint FROM hosts WHERE state != 'awaiting')`,
			sourceNet, millis(now)).Scan(&total, &source); err != nil {
			return err
		}
		if total >= lim.MaxTotal || source >= lim.MaxPerSource {
			return ErrTooMany
		}
		for range 5 {
			e.UserCode = secret.UserCode()
			res, err := t.ExecContext(ctx, `INSERT INTO enrollments (device_hash, user_code, public_key, thumbprint, machine,
				source_ip, source_net, created_at, expires_at, poll_seconds) VALUES (?,?,?,?,?,?,?,?,?,?)`,
				secret.Hash(device), e.UserCode, pub.Bytes(), e.Thumbprint, toJSON(m), sourceIP, sourceNet,
				millis(now), millis(e.ExpiresAt), e.PollSeconds)
			if isUnique(err) {
				continue
			}
			if err != nil {
				return err
			}
			if e.ID, err = res.LastInsertId(); err != nil {
				return err
			}
			return s.audit(ctx, t, Actor{Principal: "key:" + e.Thumbprint, Name: "a machine nobody has authorized", Peer: sourceIP}, EnrollmentStarted, "",
				"It called itself "+quote(m.Hostname)+".", Fields{"Hostname": m.Hostname})
		}
		return ErrTooMany
	})
	if err != nil {
		return nil, "", err
	}
	return e, device, nil
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func enrollmentBy(ctx context.Context, q querier, where string, arg any) (*Enrollment, error) {
	var e Enrollment
	var pub []byte
	var machine string
	var created, expires, polled int64
	err := q.QueryRowContext(ctx, `SELECT id, user_code, public_key, thumbprint, machine, source_ip, denied, created_at,
		expires_at, poll_seconds, last_poll_at FROM enrollments WHERE `+where, arg).Scan(&e.ID, &e.UserCode, &pub,
		&e.Thumbprint, &machine, &e.SourceIP, &e.Denied, &created, &expires, &e.PollSeconds, &polled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	e.PublicKey = pub
	e.CreatedAt, e.ExpiresAt, e.lastPoll = fromMillis(created), fromMillis(expires), fromMillis(polled)
	return &e, json.Unmarshal([]byte(machine), &e.Machine)
}

// EnrollmentByDeviceCode finds the request a host polls for.
func (s *Store) EnrollmentByDeviceCode(ctx context.Context, code string) (*Enrollment, error) {
	return enrollmentBy(ctx, s.db, `device_hash = ?`, secret.Hash(code))
}

// EnrollmentByUserCode finds the request a person was shown.
func (s *Store) EnrollmentByUserCode(ctx context.Context, code string) (*Enrollment, error) {
	return enrollmentBy(ctx, s.db, `user_code = ?`, code)
}

// pollGrace forgives a poll that arrives slightly early.
const pollGrace = time.Second

// Poll records a poll and reports whether it came too soon, which lengthens
// the interval by five seconds (RFC 8628, section 3.5).
func (s *Store) Poll(ctx context.Context, e *Enrollment) (tooSoon bool, err error) {
	now := s.now()
	interval := time.Duration(e.PollSeconds) * time.Second
	tooSoon = !e.lastPoll.IsZero() && now.Sub(e.lastPoll) < interval-pollGrace
	if tooSoon && e.PollSeconds < 60 {
		e.PollSeconds += 5
	}
	_, err = s.db.ExecContext(ctx, `UPDATE enrollments SET last_poll_at = ?, poll_seconds = ? WHERE id = ?`,
		millis(now), e.PollSeconds, e.ID)
	return tooSoon, err
}

// UseAssertion records an assertion's id, once its signature is verified.
func (s *Store) UseAssertion(ctx context.Context, thumbprint, jti string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO used_assertions (hash, expires_at) VALUES (?,?)`,
		secret.Hash(thumbprint+"\n"+jti), millis(expires))
	if isUnique(err) {
		return ErrReplay
	}
	return err
}

// maxAwaitingPerOwner bounds the claims one person may leave for staff.
const maxAwaitingPerOwner = 20

// Claim makes the machine with a user code a host that belongs to a. Unless
// approved, it waits for staff.
func (s *Store) Claim(ctx context.Context, a Actor, userCode, label, profile string, approved bool, approvalLifetime time.Duration) (*Host, error) {
	var id string
	err := s.tx(ctx, func(t *sql.Tx) error {
		e, err := enrollmentBy(ctx, t, `user_code = ?`, userCode)
		switch {
		case err != nil:
			return err
		case e.Denied || !s.now().Before(e.ExpiresAt):
			return ErrExpired
		}
		state, event := StateActive, MachineAuthorized
		if !approved {
			state, event = StateAwaiting, MachineRequested
			var n int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM hosts WHERE state = 'awaiting' AND owner = ?`, a.Principal).Scan(&n); err != nil {
				return err
			}
			if n >= maxAwaitingPerOwner {
				return ErrTooMany
			}
			// Staff may take days; the host goes on polling meanwhile.
			if _, err := t.ExecContext(ctx, `UPDATE enrollments SET expires_at = ? WHERE thumbprint = ? AND denied = 0`,
				millis(s.now().Add(approvalLifetime)), e.Thumbprint); err != nil {
				return err
			}
		}
		id, err = s.addHost(ctx, t, a, e.PublicKey, e.Thumbprint, label, profile, state, e.Machine, e.SourceIP)
		if err != nil {
			return err
		}
		return s.audit(ctx, t, a, event, id, "It called itself "+quote(e.Machine.Hostname)+", from "+e.SourceIP+".",
			Fields{"Name": label, "Hostname": e.Machine.Hostname, "Address": e.SourceIP, "Key": e.Thumbprint, "Profile": profile})
	})
	if err != nil {
		return nil, err
	}
	return s.Host(ctx, id)
}

// RefuseEnrollment turns down a request that nobody has claimed.
func (s *Store) RefuseEnrollment(ctx context.Context, a Actor, userCode string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		e, err := enrollmentBy(ctx, t, `user_code = ?`, userCode)
		if err != nil {
			return err
		}
		if _, err := hostBy(ctx, t, `thumbprint = ?`, e.Thumbprint); !errors.Is(err, ErrNotFound) {
			return errors.Join(err, ErrTaken)
		}
		if _, err := t.ExecContext(ctx, `UPDATE enrollments SET denied = 1 WHERE id = ?`, e.ID); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineRefused, "", "It called itself "+quote(e.Machine.Hostname)+", from "+e.SourceIP+".",
			Fields{"Hostname": e.Machine.Hostname, "Address": e.SourceIP, "Key": e.Thumbprint})
	})
}

func (s *Store) addHost(ctx context.Context, t *sql.Tx, a Actor, pub []byte, thumb, label, profile, state string, m api.Machine, ip string) (string, error) {
	if _, err := hostBy(ctx, t, `thumbprint = ?`, thumb); !errors.Is(err, ErrNotFound) {
		return "", errors.Join(err, ErrTaken)
	}
	for range 5 {
		id := secret.HostID()
		_, err := t.ExecContext(ctx, `INSERT INTO hosts (id, label, public_key, thumbprint, state, owner, owner_name, profile,
			machine, source_ip, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, id, label, pub, thumb, state,
			a.Principal, a.Name, profile, toJSON(m), ip, millis(s.now()))
		if !isUnique(err) {
			return id, err
		}
	}
	return "", errors.New("no free host id")
}

// Register adds a host by its public key, without a request from it.
func (s *Store) Register(ctx context.Context, a Actor, pub *mldsa.PublicKey, label, profile string) (*Host, error) {
	var id string
	err := s.tx(ctx, func(t *sql.Tx) (err error) {
		if id, err = s.addHost(ctx, t, a, pub.Bytes(), api.KeyThumbprint(pub), label, profile, StateActive, api.Machine{}, ""); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineRegistered, id, "Key "+api.KeyThumbprint(pub)+".",
			Fields{"Name": label, "Key": api.KeyThumbprint(pub), "Profile": profile})
	})
	if err != nil {
		return nil, err
	}
	return s.Host(ctx, id)
}
