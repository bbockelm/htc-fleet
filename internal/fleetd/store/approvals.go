package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/approvals"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// What an approval rests on, as the audit log has it.
const (
	BasisCode        = "code"        // a person confirmed the code that the machine showed
	BasisFingerprint = "fingerprint" // staff entered the key's fingerprint
	BasisList        = "list"        // the key was on a list
)

// ErrNotNow means that a machine has not asked for too long to be let in.
var ErrNotNow = errors.New("the machine has to ask again first")

// ChangedError means that a list no longer means what a person was shown.
type ChangedError struct{ Now *approvals.Result }

func (ChangedError) Error() string { return "the list means something else now" }

// MismatchError means that a fingerprint is not the machine's.
type MismatchError struct {
	Other *approvals.Other // the waiting machine that it belongs to, or nil
}

func (MismatchError) Error() string { return "the fingerprint is another one" }

// ApprovalList is a list of machines that was approved.
type ApprovalList struct {
	ID        string
	Group     string
	Source    string
	Profile   string
	Digest    string // of what was uploaded
	By        Actor
	CreatedAt time.Time
	ExpiresAt time.Time
	// Of its machines, by what became of them. One that a later list has is
	// counted there.
	Used, Unused, Expired, Withdrawn int
	Keys                             []ListedKey // only from ApprovalList
}

// ListedKey is one machine of an approved list.
type ListedKey struct {
	approvals.Key
	UsedAt      time.Time
	HostID      string
	WithdrawnAt time.Time
	Contact     *approvals.Contact // nil if it never asked
}

const unusedKey = `used_at = 0 AND withdrawn_at = 0`

// Known reads what lists are compared with.
func (s *Store) Known(ctx context.Context) (*approvals.Known, error) {
	var k *approvals.Known
	err := s.tx(ctx, func(t *sql.Tx) error {
		var err error
		k, err = s.known(ctx, t)
		return err
	})
	return k, err
}

func (s *Store) known(ctx context.Context, t *sql.Tx) (*approvals.Known, error) {
	contacts, err := contactsWhere(ctx, t, `1 = 1`)
	if err != nil {
		return nil, err
	}
	var members []*approvals.Member
	err = each(ctx, t, func(scan func(...any) error) error {
		m := &approvals.Member{}
		var state, owner string
		if err := scan(&m.ID, &m.Label, &m.Thumbprint, &m.Hostname, &m.Serial, &m.Owner, &owner, &state); err != nil {
			return err
		}
		m.Owner, m.Awaiting, m.Revoked = name(m.Owner, owner), state == StateAwaiting, state == StateRevoked
		members = append(members, m)
		return nil
	}, `SELECT id, label, client_id, COALESCE(json_extract(machine, '$.hostname'), ''), COALESCE(json_extract(machine, '$.serial'), ''),
		owner_name, owner, state FROM hosts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var open []*approvals.Approval
	err = each(ctx, t, func(scan func(...any) error) error {
		a := &approvals.Approval{}
		if err := scan(&a.List, &a.Group, &a.Key.Thumbprint, &a.Key.Serial, &a.Key.Hostname, &a.Key.Label); err != nil {
			return err
		}
		open = append(open, a)
		return nil
	}, `SELECT l.id, l.name, k.client_id, k.serial, k.hostname, k.label FROM approved_keys k JOIN approval_lists l ON l.id = k.list_id
		WHERE `+unusedKey+` AND l.expires_at > ?`, millis(s.now()))
	return approvals.NewKnown(s.now(), contacts, members, open), err
}

// each calls fn for every row of a query.
func each(ctx context.Context, q querier, fn func(scan func(...any) error) error, query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := fn(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

// CheckList says what approving a list would do, and changes nothing.
func (s *Store) CheckList(ctx context.Context, l *approvals.List) (*approvals.Result, error) {
	k, err := s.Known(ctx)
	if err != nil {
		return nil, err
	}
	return approvals.Check(l, k), nil
}

// ApproveList approves the machines of a list that CheckList finds ready or
// expected. Those with an open request are let in now and the others when
// they ask. If shown is not empty, it is the token of the result that a person
// saw, and nothing happens if the result is another one by now. The id is
// empty if there was nothing to approve.
func (s *Store) ApproveList(ctx context.Context, a Actor, l *approvals.List, shown string) (id string, res *approvals.Result, err error) {
	err = s.InTx(ctx, func(ctx context.Context) error {
		t := s.current(ctx).root.t
		k, err := s.known(ctx, t)
		if err != nil {
			return err
		}
		res = approvals.Check(l, k)
		if shown != "" && shown != res.Token {
			return ChangedError{res}
		}
		if res.Approves() == 0 {
			return nil
		}
		id = secret.ID("l-")
		if _, err := t.ExecContext(ctx, `INSERT INTO approval_lists (id, name, source, profile, digest, by, by_name, created_at, expires_at)
			VALUES (?,?,?,?,?,?,?,?,?)`, id, l.Group, l.Source, l.Profile, l.Digest(), a.Principal, a.Name, millis(s.now()), millis(l.Expires)); err != nil {
			return err
		}
		if err := s.audit(ctx, t, a, ApprovalCreated, "", fmt.Sprintf("List %s, %s, from %s: %d of its %d machines.",
			id, quote(l.Group), quote(l.Source), res.Approves(), len(l.Keys)),
			Fields{"List": id, "Group": l.Group, "Source": l.Source, "Profile": l.Profile, "Digest": l.Digest(), "Count": res.Approves(),
				"Listed": len(l.Keys), "Expires": l.Expires.Unix()}); err != nil {
			return err
		}
		for i := range res.Rows {
			if r := &res.Rows[i]; r.Outcome == approvals.Ready || r.Outcome == approvals.Expected {
				if err := s.approveKey(ctx, t, id, r); err != nil {
					return err
				}
			}
		}
		// Those that this list replaced have nothing left to say.
		_, err = t.ExecContext(ctx, `DELETE FROM approval_lists WHERE id NOT IN (SELECT list_id FROM approved_keys)`)
		return err
	})
	if err != nil {
		id = ""
	}
	return id, res, err
}

// approveKey stores one key of a list, and lets its machine in if it has an
// open request.
func (s *Store) approveKey(ctx context.Context, t *sql.Tx, list string, r *approvals.Row) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM approved_keys WHERE client_id = ? AND `+unusedKey, r.Thumbprint); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO approved_keys (list_id, client_id, serial, hostname, label) VALUES (?,?,?,?,?)`,
		list, r.Thumbprint, r.Serial, r.Hostname, r.Label); err != nil || r.Contact == nil {
		return err
	}
	var open int
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_codes WHERE client_id = ? AND expires_at > ? AND `+undecided,
		r.Thumbprint, millis(s.now())).Scan(&open); err != nil || open == 0 {
		return err
	}
	h, err := s.admitListed(ctx, t, r.Thumbprint, r.Contact.Machine, r.Contact.LastFrom)
	if err != nil || h == nil {
		return err
	}
	return s.answerOpen(ctx, h, 0)
}

// admitListed makes a client that asks a host, if a list has approved its key
// and agrees with what the machine says. It returns nil if not.
func (s *Store) admitListed(ctx context.Context, t *sql.Tx, clientID string, m api.Machine, ip string) (*Host, error) {
	k := approvals.Key{ApprovedKey: api.ApprovedKey{Thumbprint: clientID}}
	var list, group, source, profile, digest string
	var by Actor
	err := t.QueryRowContext(ctx, `SELECT l.id, l.name, l.source, l.profile, l.digest, l.by, l.by_name, k.serial, k.hostname, k.label
		FROM approved_keys k JOIN approval_lists l ON l.id = k.list_id WHERE k.client_id = ? AND `+unusedKey+` AND l.expires_at > ?`,
		clientID, millis(s.now())).Scan(&list, &group, &source, &profile, &digest, &by.Principal, &by.Name, &k.Serial, &k.Hostname, &k.Label)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || !k.Admits(clientID, m) {
		return nil, err
	}
	label := approvals.Label(k.Label, &m)
	id, err := s.addHost(ctx, t, by, clientID, label, profile, StateActive, m, ip)
	if err != nil {
		return nil, err
	}
	if err := execOne(ctx, t, ErrState, `UPDATE approved_keys SET used_at = ?, host_id = ? WHERE list_id = ? AND client_id = ? AND `+unusedKey,
		millis(s.now()), id, list, clientID); err != nil {
		return nil, err
	}
	if err := s.audit(ctx, t, by, MachineAuthorized, id, fmt.Sprintf("It was on the list %s, from %s. It called itself %s, from %s.",
		quote(group), quote(source), quote(m.Hostname), ip), Fields{"Name": label, "Hostname": m.Hostname, "Address": ip, "Key": clientID,
		"Profile": profile, "Basis": BasisList, "List": list, "Group": group, "Source": source, "Digest": digest}); err != nil {
		return nil, err
	}
	return hostBy(ctx, t, `id = ?`, id)
}

func (s *Store) listsWhere(ctx context.Context, t *sql.Tx, where string, args ...any) ([]*ApprovalList, error) {
	var out []*ApprovalList
	now := millis(s.now())
	err := each(ctx, t, func(scan func(...any) error) error {
		l := &ApprovalList{}
		var created, expires int64
		if err := scan(&l.ID, &l.Group, &l.Source, &l.Profile, &l.Digest, &l.By.Principal, &l.By.Name, &created, &expires,
			&l.Used, &l.Withdrawn, &l.Unused); err != nil {
			return err
		}
		l.CreatedAt, l.ExpiresAt = fromMillis(created), fromMillis(expires)
		if expires <= now {
			l.Unused, l.Expired = 0, l.Unused
		}
		out = append(out, l)
		return nil
	}, `SELECT l.id, l.name, l.source, l.profile, l.digest, l.by, l.by_name, l.created_at, l.expires_at,
		SUM(k.used_at != 0), SUM(k.withdrawn_at != 0), SUM(k.used_at = 0 AND k.withdrawn_at = 0)
		FROM approval_lists l JOIN approved_keys k ON k.list_id = l.id WHERE `+where+` GROUP BY l.id ORDER BY l.created_at DESC, l.id`, args...)
	return out, err
}

// ApprovalLists returns the lists that were approved, newest first, without
// their keys.
func (s *Store) ApprovalLists(ctx context.Context) (out []*ApprovalList, err error) {
	err = s.tx(ctx, func(t *sql.Tx) error {
		out, err = s.listsWhere(ctx, t, `1 = 1`)
		return err
	})
	return out, err
}

// ApprovalList returns one list with its keys.
func (s *Store) ApprovalList(ctx context.Context, id string) (*ApprovalList, error) {
	var l *ApprovalList
	err := s.tx(ctx, func(t *sql.Tx) error {
		found, err := s.listsWhere(ctx, t, `l.id = ?`, id)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return ErrNotFound
		}
		l = found[0]
		if err := each(ctx, t, func(scan func(...any) error) error {
			var k ListedKey
			var used, withdrawn int64
			if err := scan(&k.Thumbprint, &k.Serial, &k.Hostname, &k.Label, &used, &k.HostID, &withdrawn); err != nil {
				return err
			}
			k.UsedAt, k.WithdrawnAt = fromMillis(used), fromMillis(withdrawn)
			l.Keys = append(l.Keys, k)
			return nil
		}, `SELECT client_id, serial, hostname, label, used_at, host_id, withdrawn_at FROM approved_keys WHERE list_id = ? ORDER BY rowid`, id); err != nil {
			return err
		}
		contacts, err := contactsWhere(ctx, t, `client_id IN (SELECT client_id FROM approved_keys WHERE list_id = ?)`, id)
		if err != nil {
			return err
		}
		of := map[string]*approvals.Contact{}
		for _, c := range contacts {
			of[c.Thumbprint] = c
		}
		for i := range l.Keys {
			l.Keys[i].Contact = of[l.Keys[i].Thumbprint]
		}
		return nil
	})
	return l, err
}

// WithdrawList ends the approvals of a list that have not been used, and
// returns how many there were. It returns ErrState if there were none.
func (s *Store) WithdrawList(ctx context.Context, a Actor, id string) (n int, err error) {
	err = s.tx(ctx, func(t *sql.Tx) error {
		found, err := s.listsWhere(ctx, t, `l.id = ?`, id)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return ErrNotFound
		}
		l := found[0]
		if n = l.Unused; n == 0 {
			return ErrState
		}
		if _, err := t.ExecContext(ctx, `UPDATE approved_keys SET withdrawn_at = ? WHERE list_id = ? AND `+unusedKey, millis(s.now()), id); err != nil {
			return err
		}
		return s.audit(ctx, t, a, ApprovalWithdrawn, "", fmt.Sprintf("List %s, %s: %d machines that had not joined.", id, quote(l.Group), n),
			Fields{"List": id, "Group": l.Group, "Source": l.Source, "Digest": l.Digest, "Count": n})
	})
	return n, err
}

// Evidence is why staff trust that a key belongs to a machine: its
// fingerprint, as they entered it, or the person who confirmed its code.
type Evidence struct {
	Fingerprint string
	Person      bool
}

// ApproveMachine lets one machine in. contact is the id of its Contact. If
// nobody has claimed the machine it belongs to a, with a name and a profile.
func (s *Store) ApproveMachine(ctx context.Context, a Actor, contact string, e Evidence, label, profile string) (h *Host, err error) {
	var c *approvals.Contact
	err = s.InTx(ctx, func(ctx context.Context) error {
		t := s.current(ctx).root.t
		if c, err = oneContact(ctx, t, `id = ?`, contact); err != nil {
			return err
		}
		h, err = hostBy(ctx, t, `client_id = ?`, c.Thumbprint)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			return err
		case h.State == StateRevoked:
			return ErrRevoked
		case h.State != StateAwaiting:
			return ErrState
		}
		basis := BasisFingerprint
		switch {
		case !e.Person:
			if err := matches(ctx, t, s, c, e.Fingerprint); err != nil {
				return err
			}
		case h == nil:
			return ErrState // nobody confirmed anything
		default:
			basis = BasisCode
		}
		if h == nil {
			h, err = s.adopt(ctx, t, a, c, approvals.Label(label, &c.Machine), profile)
			return err
		}
		return s.approveAwaiting(ctx, t, a, h, basis)
	})
	if m, ok := errors.AsType[MismatchError](err); ok {
		detail, f := "It was about a machine that calls itself "+quote(c.Machine.Hostname)+".", Fields{"Key": c.Thumbprint, "Hostname": c.Machine.Hostname}
		if m.Other != nil {
			detail += " It is the fingerprint of " + quote(m.Other.Label) + ", which waits too."
			f["Other"] = m.Other.Label
		}
		host := ""
		if h != nil {
			host = h.ID
		}
		return nil, errors.Join(err, s.Audit(context.WithoutCancel(ctx), a, ApprovalMismatch, host, detail, f))
	}
	if err != nil {
		return nil, err
	}
	return h, nil
}

// ApproveHost lets in a host that waits for staff: one that a person claimed
// who may not add machines.
func (s *Store) ApproveHost(ctx context.Context, a Actor, id string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `id = ?`, id)
		if err != nil {
			return err
		}
		return s.approveAwaiting(ctx, t, a, h, BasisCode)
	})
}

func (s *Store) approveAwaiting(ctx context.Context, t *sql.Tx, a Actor, h *Host, basis string) error {
	if err := execOne(ctx, t, ErrState, `UPDATE hosts SET state = 'active' WHERE id = ? AND state = 'awaiting'`, h.ID); err != nil {
		return err
	}
	detail := "Its fingerprint was entered."
	if basis == BasisCode {
		detail = name(h.OwnerName, h.Owner) + " had confirmed its code."
	}
	h.State = StateActive
	return s.audit(ctx, t, a, MachineApproved, h.ID, detail, Fields{"Basis": basis, "Key": h.Thumbprint, "Owner": h.Owner})
}

// matches compares a fingerprint that a person entered with a machine's.
func matches(ctx context.Context, t *sql.Tx, s *Store, c *approvals.Contact, entered string) error {
	if entered == c.Thumbprint {
		return nil
	}
	k, err := s.known(ctx, t)
	if err != nil {
		return err
	}
	return MismatchError{k.WaitingWith(entered)}
}

// adopt makes the machine of a key a host of the person who let it in.
func (s *Store) adopt(ctx context.Context, t *sql.Tx, a Actor, c *approvals.Contact, label, profile string) (*Host, error) {
	var clients int
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients WHERE id = ?`, c.Thumbprint).Scan(&clients); err != nil || clients == 0 {
		return nil, errors.Join(err, ErrNotNow)
	}
	id, err := s.addHost(ctx, t, a, c.Thumbprint, label, profile, StateActive, c.Machine, c.LastFrom)
	if err != nil {
		return nil, err
	}
	if err := s.audit(ctx, t, a, MachineAuthorized, id, "Its fingerprint was entered. It called itself "+quote(c.Machine.Hostname)+", from "+c.LastFrom+".",
		Fields{"Name": label, "Hostname": c.Machine.Hostname, "Address": c.LastFrom, "Key": c.Thumbprint, "Profile": profile, "Basis": BasisFingerprint}); err != nil {
		return nil, err
	}
	h, err := hostBy(ctx, t, `id = ?`, id)
	if err != nil {
		return nil, err
	}
	return h, s.answerOpen(ctx, h, 0)
}

// TurnDown refuses one machine. It may ask again.
func (s *Store) TurnDown(ctx context.Context, a Actor, contact string) error {
	return s.InTx(ctx, func(ctx context.Context) error {
		t := s.current(ctx).root.t
		c, err := oneContact(ctx, t, `id = ?`, contact)
		if err != nil {
			return err
		}
		h, err := hostBy(ctx, t, `client_id = ?`, c.Thumbprint)
		if err == nil {
			return s.Deny(ctx, a, h.ID)
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := s.refuseOpen(ctx, c.Thumbprint); err != nil {
			return err
		}
		return s.RefuseEnrollment(ctx, a, &Enrollment{ClientID: c.Thumbprint, Machine: c.Machine, SourceIP: c.LastFrom})
	})
}
