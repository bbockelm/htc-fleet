package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/approvals"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// What an approval rests on, as the audit log has it.
const (
	BasisCode  = "code"  // a person confirmed the code that the machine showed
	BasisList  = "list"  // the key was on a list
	BasisGrant = "grant" // as BasisCode, by a person whom staff let add machines
	// As BasisCode, by an approver of the team or institution that vouches
	// for the machine.
	BasisTeam        = "team"
	BasisInstitution = "institution"
)

// ChangedError means that a list no longer means what a person was shown.
type ChangedError struct{ Now *approvals.Result }

func (ChangedError) Error() string { return "the list means something else now" }

// NotLookError means that a person chose to approve a key that is not one to
// look at, or is not on the list.
type NotLookError struct{ Thumbprint string }

func (e NotLookError) Error() string {
	return "key " + e.Thumbprint + " is not one to look at on the list"
}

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
	// Of its machines, by what became of them. One that was withdrawn or
	// moved to a later list counts as withdrawn.
	Used, Unused, Expired, Withdrawn int
	Keys                             []ListedKey // only from ApprovalList
}

// ListedKey is one machine of an approved list.
type ListedKey struct {
	approvals.Key
	UsedAt      time.Time
	HostID      string
	WithdrawnAt time.Time
	MovedTo     string // the later list that took the key, if one did
	// Refused means that a person turned the key down after the list was
	// approved, so the list no longer lets it in.
	Refused bool
	Contact *approvals.Contact // nil if it never asked
}

const unusedKey = `used_at = 0 AND withdrawn_at = 0`

// Known reads what a list is compared with: what is known of its keys, of
// the machines that wait, and of the fleet.
func (s *Store) Known(ctx context.Context, l *approvals.List) (*approvals.Known, error) {
	var k *approvals.Known
	err := s.tx(ctx, func(t *sql.Tx) error {
		var err error
		k, err = s.known(ctx, t, l)
		return err
	})
	return k, err
}

func (s *Store) known(ctx context.Context, t *sql.Tx, l *approvals.List) (*approvals.Known, error) {
	keys := make([]string, len(l.Keys))
	for i, k := range l.Keys {
		keys[i] = k.Thumbprint
	}
	now := s.now()
	contacts, err := s.contactsWhere(ctx, t, `last_at > ? OR client_id IN (SELECT value FROM json_each(?))
		OR client_id IN (SELECT client_id FROM hosts WHERE state = 'awaiting')`, millis(now.Add(-approvals.WaitingFor)), toJSON(keys))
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
		var by, byName string
		if err := scan(&a.List, &a.Group, &a.Profile, &by, &byName, &a.Key.Thumbprint, &a.Key.Serial, &a.Key.Hostname, &a.Key.Label); err != nil {
			return err
		}
		a.By = name(byName, by)
		open = append(open, a)
		return nil
	}, `SELECT l.id, l.name, l.profile, l.by, l.by_name, k.client_id, k.serial, k.hostname, k.label
		FROM approved_keys k JOIN approval_lists l ON l.id = k.list_id WHERE `+unusedKey+` AND l.expires_at > ?`, millis(now))
	return approvals.NewKnown(now, contacts, members, open), err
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
	k, err := s.Known(ctx, l)
	if err != nil {
		return nil, err
	}
	return approvals.Check(l, k), nil
}

// ApproveList approves the machines of a list that CheckList finds ready,
// asked or expected, and those of accept, which a person chose to approve
// although CheckList has them looked at. Those with an open request are let
// in now and the others when they ask. A key that another list has moves to
// this one. If shown is not empty, it is the token of the result that a
// person saw, and nothing happens if the result is another one by now. The id
// is empty if there was nothing to approve.
func (s *Store) ApproveList(ctx context.Context, a Actor, l *approvals.List, shown string, accept []string) (id string, res *approvals.Result, err error) {
	err = s.InTx(ctx, func(ctx context.Context) error {
		t := s.current(ctx).root.t
		k, err := s.known(ctx, t, l)
		if err != nil {
			return err
		}
		res = approvals.Check(l, k)
		if shown != "" && shown != res.Token {
			return ChangedError{res}
		}
		for _, thumbprint := range accept {
			i := slices.IndexFunc(res.Rows, func(r approvals.Row) bool { return r.Thumbprint == thumbprint })
			if i < 0 || res.Rows[i].Outcome != approvals.Look {
				return NotLookError{thumbprint}
			}
		}
		var approved []*approvals.Row
		for i := range res.Rows {
			if r := &res.Rows[i]; r.Outcome.Approvable() || r.Outcome == approvals.Look && slices.Contains(accept, r.Thumbprint) {
				approved = append(approved, r)
			}
		}
		if len(approved) == 0 {
			return nil
		}
		id = secret.ID("l-")
		if _, err := t.ExecContext(ctx, `INSERT INTO approval_lists (id, name, source, profile, digest, by, by_name, created_at, expires_at)
			VALUES (?,?,?,?,?,?,?,?,?)`, id, l.Group, l.Source, l.Profile, l.Digest(), a.Principal, a.Name, millis(s.now()), millis(l.Expires)); err != nil {
			return err
		}
		keys := make([]auditKey, len(approved))
		for i, r := range approved {
			keys[i] = auditKey{r.Thumbprint, r.Serial, r.Hostname, r.Outcome == approvals.Look}
		}
		if err := s.audit(ctx, t, a, ApprovalCreated, "", fmt.Sprintf("List %s, %s, from %s: %d of its %d machines.",
			id, quote(l.Group), quote(l.Source), len(approved), len(l.Keys)),
			Fields{"List": id, "Group": l.Group, "Source": l.Source, "Profile": l.Profile, "Digest": l.Digest(), "Count": len(approved),
				"Listed": len(l.Keys), "Expires": l.Expires.Unix(), "Keys": keys}); err != nil {
			return err
		}
		for _, r := range approved {
			if err := s.approveKey(ctx, t, a, id, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		id = ""
	}
	return id, res, err
}

// auditKey is a key as the audit log has it.
type auditKey struct {
	Key      string `json:"key"`
	Serial   string `json:"serial,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Accepted bool   `json:"accepted,omitempty"` // a person approved it although it was one to look at
}

// approveKey stores one key of a list, and lets its machine in if it has an
// open request.
func (s *Store) approveKey(ctx context.Context, t *sql.Tx, a Actor, list string, r *approvals.Row) error {
	if err := s.moveKey(ctx, t, a, list, r); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO approved_keys (list_id, client_id, serial, hostname, label) VALUES (?,?,?,?,?)`,
		list, r.Thumbprint, r.Serial, r.Hostname, r.Label); err != nil || r.Contact == nil || !r.Contact.Open {
		return err
	}
	h, err := s.admitListed(ctx, t, r.Thumbprint, r.Contact.Machine, r.Contact.LastFrom)
	if err != nil || h == nil {
		return err
	}
	return s.answerOpen(ctx, h)
}

// moveKey takes a key off the open lists that have it.
func (s *Store) moveKey(ctx context.Context, t *sql.Tx, a Actor, list string, r *approvals.Row) error {
	var from []*ApprovalList
	err := each(ctx, t, func(scan func(...any) error) error {
		l := &ApprovalList{}
		if err := scan(&l.ID, &l.Group); err != nil {
			return err
		}
		from = append(from, l)
		return nil
	}, `SELECT l.id, l.name FROM approved_keys k JOIN approval_lists l ON l.id = k.list_id
		WHERE k.client_id = ? AND `+unusedKey+` AND l.expires_at > ? ORDER BY l.id`, r.Thumbprint, millis(s.now()))
	if err != nil {
		return err
	}
	for _, l := range from {
		if _, err := t.ExecContext(ctx, `UPDATE approved_keys SET withdrawn_at = ?, moved_to = ? WHERE list_id = ? AND client_id = ?`,
			millis(s.now()), list, l.ID, r.Thumbprint); err != nil {
			return err
		}
		if err := s.audit(ctx, t, a, ApprovalKeyWithdrawn, "", fmt.Sprintf("Key %s of the list %s, %s, moved to the list %s.", r.Thumbprint, l.ID, quote(l.Group), list),
			Fields{"List": l.ID, "Group": l.Group, "Keys": []auditKey{{Key: r.Thumbprint, Serial: r.Serial, Hostname: r.Hostname}}, "MovedTo": list}); err != nil {
			return err
		}
	}
	return nil
}

// admitListed makes a client that asks a host, if an open list has approved
// its key and agrees with what the machine says. A list does not admit a key
// that a person turned down after the list was approved. It returns nil if
// no list admits the key.
func (s *Store) admitListed(ctx context.Context, t *sql.Tx, clientID string, m api.Machine, ip string) (*Host, error) {
	k := approvals.Key{ApprovedKey: api.ApprovedKey{Thumbprint: clientID}}
	var list, group, source, profile, digest string
	var by Actor
	err := t.QueryRowContext(ctx, `SELECT l.id, l.name, l.source, l.profile, l.digest, l.by, l.by_name, k.serial, k.hostname, k.label
		FROM approved_keys k JOIN approval_lists l ON l.id = k.list_id WHERE k.client_id = ? AND `+unusedKey+` AND l.expires_at > ?
		AND NOT EXISTS (SELECT 1 FROM contacts c WHERE c.client_id = k.client_id AND c.refused_at >= l.created_at)
		ORDER BY l.created_at DESC, l.id LIMIT 1`,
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
			if err := scan(&k.Thumbprint, &k.Serial, &k.Hostname, &k.Label, &used, &k.HostID, &withdrawn, &k.MovedTo); err != nil {
				return err
			}
			k.UsedAt, k.WithdrawnAt = fromMillis(used), fromMillis(withdrawn)
			l.Keys = append(l.Keys, k)
			return nil
		}, `SELECT client_id, serial, hostname, label, used_at, host_id, withdrawn_at, moved_to FROM approved_keys WHERE list_id = ? ORDER BY rowid`, id); err != nil {
			return err
		}
		contacts, err := s.contactsWhere(ctx, t, `client_id IN (SELECT client_id FROM approved_keys WHERE list_id = ?)`, id)
		if err != nil {
			return err
		}
		of := map[string]*approvals.Contact{}
		for _, c := range contacts {
			of[c.Thumbprint] = c
		}
		for i := range l.Keys {
			k := &l.Keys[i]
			if k.Contact = of[k.Thumbprint]; k.Contact != nil {
				k.Refused = !k.Contact.Refused.IsZero() && !k.Contact.Refused.Before(l.CreatedAt)
			}
		}
		return nil
	})
	return l, err
}

// WithdrawList ends the approvals of a list that have not been used, and
// returns how many there were. It returns ErrState if there were none.
func (s *Store) WithdrawList(ctx context.Context, a Actor, id string) (n int, err error) {
	return s.withdraw(ctx, a, id, "")
}

// WithdrawKey ends the approval of one key of a list. It returns ErrState if
// the key was used or withdrawn, or the list ended.
func (s *Store) WithdrawKey(ctx context.Context, a Actor, id, thumbprint string) error {
	_, err := s.withdraw(ctx, a, id, thumbprint)
	return err
}

// withdraw ends the unused approvals of a list, or of one key of it if
// thumbprint is not empty.
func (s *Store) withdraw(ctx context.Context, a Actor, id, thumbprint string) (n int, err error) {
	err = s.tx(ctx, func(t *sql.Tx) error {
		found, err := s.listsWhere(ctx, t, `l.id = ?`, id)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return ErrNotFound
		}
		l := found[0]
		if l.Unused == 0 {
			return ErrState
		}
		var keys []auditKey
		if err := each(ctx, t, func(scan func(...any) error) error {
			var k auditKey
			if err := scan(&k.Key, &k.Serial, &k.Hostname); err != nil {
				return err
			}
			keys = append(keys, k)
			return nil
		}, `SELECT client_id, serial, hostname FROM approved_keys WHERE list_id = ? AND `+unusedKey+` AND (? = '' OR client_id = ?) ORDER BY rowid`,
			id, thumbprint, thumbprint); err != nil {
			return err
		}
		if n = len(keys); n == 0 {
			return ErrState
		}
		if _, err := t.ExecContext(ctx, `UPDATE approved_keys SET withdrawn_at = ? WHERE list_id = ? AND `+unusedKey+` AND (? = '' OR client_id = ?)`,
			millis(s.now()), id, thumbprint, thumbprint); err != nil {
			return err
		}
		f := Fields{"List": id, "Group": l.Group, "Source": l.Source, "Digest": l.Digest, "Count": n, "Keys": keys}
		if thumbprint != "" {
			return s.audit(ctx, t, a, ApprovalKeyWithdrawn, "", fmt.Sprintf("Key %s of the list %s, %s.", thumbprint, id, quote(l.Group)), f)
		}
		return s.audit(ctx, t, a, ApprovalWithdrawn, "", fmt.Sprintf("List %s, %s: %d machines that had not joined.", id, quote(l.Group), n), f)
	})
	return n, err
}

// ApproveHost lets in a host that waits for staff: one that a person claimed
// who may not add machines. Staff have lifetime from the claim to do so.
func (s *Store) ApproveHost(ctx context.Context, a Actor, id string, lifetime time.Duration) error {
	return s.ApproveHostAs(ctx, a, id, lifetime, BasisCode, Sponsor{})
}

// ApproveHostAs is ApproveHost, saying what the approval rests on: BasisCode
// for staff, or BasisTeam or BasisInstitution for an approver of asked, which
// the machine must still ask. A machine whose owner is no longer in what it
// asks is ErrNotMember to an approver; staff approve it for nobody.
func (s *Store) ApproveHostAs(ctx context.Context, a Actor, id string, lifetime time.Duration, basis string, asked Sponsor) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `id = ?`, id)
		if err != nil {
			return err
		}
		if byApprover(basis) && h.Sponsor != asked {
			return ErrState
		}
		return s.approveAwaiting(ctx, t, a, h, lifetime, basis)
	})
}

// byApprover says that an approval rests on an approver of a team or
// institution.
func byApprover(basis string) bool { return basis == BasisTeam || basis == BasisInstitution }

func (s *Store) approveAwaiting(ctx context.Context, t *sql.Tx, a Actor, h *Host, lifetime time.Duration, basis string) error {
	if err := execOne(ctx, t, ErrState, `UPDATE hosts SET state = 'active' WHERE id = ? AND state = 'awaiting' AND `+askedAfter,
		h.ID, millis(s.now().Add(-lifetime))); err != nil {
		return err
	}
	if _, err := mayAsk(ctx, t, h.Owner, h.Sponsor); errors.Is(err, ErrNotMember) {
		if byApprover(basis) {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE hosts SET sponsor_kind = '', sponsor_id = '' WHERE id = ?`, h.ID); err != nil {
			return err
		}
		h.Sponsor = Sponsor{}
	} else if err != nil {
		return err
	}
	f := Fields{"Basis": basis, "Key": h.Thumbprint, "Owner": h.Owner}
	if !h.Sponsor.IsZero() {
		f["Sponsor"], f["SponsorID"] = h.Sponsor.Kind, h.Sponsor.ID
	}
	if err := s.audit(ctx, t, a, MachineApproved, h.ID, name(h.OwnerName, h.Owner)+" had confirmed its code.", f); err != nil {
		return err
	}
	return s.sponsored(ctx, t, a, h, h.Sponsor)
}
