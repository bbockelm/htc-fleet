package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// sponsorSchema holds who may approve machines for teams and institutions,
// and which teams and institutions have vouched for each machine since it
// was last approved.
const sponsorSchema = `
CREATE TABLE IF NOT EXISTS approvers (
	scope_kind TEXT NOT NULL CHECK (scope_kind IN ('team', 'institution')),
	scope_id   TEXT NOT NULL,
	kind       TEXT NOT NULL CHECK (kind IN ('person', 'group')),
	value      TEXT NOT NULL,
	by         TEXT NOT NULL,
	by_name    TEXT NOT NULL,
	by_staff   INTEGER NOT NULL DEFAULT 0,
	since      INTEGER NOT NULL,
	ends_at    INTEGER NOT NULL,
	PRIMARY KEY (scope_kind, scope_id, kind, value)
);
CREATE INDEX IF NOT EXISTS approvers_value ON approvers(kind, value);
-- Every team and institution whose approvers may unenroll the machine: the
-- one that vouched for it, and those it moved into since.
CREATE TABLE IF NOT EXISTS machine_sponsors (
	host_id  TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	kind     TEXT NOT NULL CHECK (kind IN ('team', 'institution')),
	scope_id TEXT NOT NULL,
	since    INTEGER NOT NULL,
	PRIMARY KEY (host_id, kind, scope_id)
);
`

// Kinds of sponsor.
const (
	SponsorTeam        = "team"
	SponsorInstitution = "institution"
)

// Roles of an appointment.
const (
	RoleAdmin    = "admin"    // of an institution, appointed by staff
	RoleApprover = "approver" // of a team or an institution
)

// ErrSponsored refuses to move a machine out of the team or institution that
// vouched for it.
var ErrSponsored = errors.New("the machine stays with the team or institution that vouched for it")

// Sponsor is a team or institution that vouches for a machine. The zero value
// is none: staff approve the machine.
type Sponsor struct {
	Kind string // SponsorTeam or SponsorInstitution
	ID   string
}

// IsZero reports whether s is none.
func (s Sponsor) IsZero() bool { return s.Kind == "" }

func (s Sponsor) valid() bool {
	return s.IsZero() && s.ID == "" || (s.Kind == SponsorTeam || s.Kind == SponsorInstitution) && s.ID != ""
}

// SponsorOption is a team or institution that a person may ask to vouch for
// a machine.
type SponsorOption struct {
	Sponsor
	Title string
	// InstitutionID is the institution of a team, if it is in one.
	InstitutionID string
}

// Appointment lets a person, or the members of a group, act for a team or
// institution until Ends.
type Appointment struct {
	Role    string
	Scope   Sponsor
	Kind    string // "person" or "group"
	Value   string // a principal or a group
	By      Actor  // who appointed them; empty for admins
	ByStaff bool
	Since   time.Time // zero for admins
	Ends    time.Time // zero for an admin from before appointments ended
}

// Live reports whether the appointment is in force at t.
func (a *Appointment) Live(t time.Time) bool { return a.Ends.IsZero() || t.Before(a.Ends) }

// Matches reports whether the appointment names a person, or one of the
// groups they signed in with.
func (a *Appointment) Matches(principal string, groups []string) bool {
	if a.Kind == "person" {
		return a.Value == principal
	}
	return slices.Contains(groups, a.Value)
}

// SetAppointmentLimit sets how long an appointment may last, and gives the
// admins appointed before appointments ended an end that far off.
func (s *Store) SetAppointmentLimit(ctx context.Context, limit time.Duration) error {
	s.appointmentLimit = limit
	if limit <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE institution_admins SET ends_at = ? WHERE ends_at = 0`, millis(s.now().Add(limit)))
	return err
}

// AppointmentLimit is how long an appointment may last.
func (s *Store) AppointmentLimit() time.Duration { return s.appointmentLimit }

// liveAdmin is the condition on institution_admins for an admin in force.
const liveAdmin = `(ends_at = 0 OR ends_at > ?)`

// Appointments returns every admin and approver, also those whose time is
// over, by scope.
func (s *Store) Appointments(ctx context.Context) ([]*Appointment, error) {
	var out []*Appointment
	err := each(ctx, s.read, func(scan func(...any) error) error {
		a := &Appointment{Role: RoleApprover}
		var byStaff int
		var since, ends int64
		if err := scan(&a.Scope.Kind, &a.Scope.ID, &a.Kind, &a.Value, &a.By.Principal, &a.By.Name, &byStaff, &since, &ends); err != nil {
			return err
		}
		a.ByStaff, a.Since, a.Ends = byStaff != 0, fromMillis(since), fromMillis(ends)
		out = append(out, a)
		return nil
	}, `SELECT scope_kind, scope_id, kind, value, by, by_name, by_staff, since, ends_at FROM approvers ORDER BY scope_kind, scope_id, kind, value`)
	if err != nil {
		return nil, err
	}
	err = each(ctx, s.read, func(scan func(...any) error) error {
		a := &Appointment{Role: RoleAdmin, Scope: Sponsor{Kind: SponsorInstitution}, ByStaff: true}
		var ends int64
		if err := scan(&a.Scope.ID, &a.Kind, &a.Value, &ends); err != nil {
			return err
		}
		a.Ends = fromMillis(ends)
		out = append(out, a)
		return nil
	}, `SELECT institution_id, kind, value, ends_at FROM institution_admins ORDER BY institution_id, kind, value`)
	return out, err
}

// ApproverScopes returns the teams and institutions for which a person, with
// the groups they signed in with, approves machines now.
func (s *Store) ApproverScopes(ctx context.Context, principal string, groups []string) ([]Sponsor, error) {
	var out []Sponsor
	err := each(ctx, s.read, func(scan func(...any) error) error {
		var sp Sponsor
		if err := scan(&sp.Kind, &sp.ID); err != nil {
			return err
		}
		out = append(out, sp)
		return nil
	}, `SELECT DISTINCT scope_kind, scope_id FROM approvers WHERE ends_at > ?
		AND ((kind = 'person' AND value = ?) OR (kind = 'group' AND value IN (SELECT value FROM json_each(?))))
		ORDER BY scope_kind, scope_id`, millis(s.now()), principal, toJSON(nonNilStrings(groups)))
	return out, err
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Covers reports whether approving for scopes takes in sp: the scope itself,
// or the institution of the team sp names. institutionOf gives a team's
// institution.
func Covers(scopes []Sponsor, sp Sponsor, institutionOf func(teamID string) string) bool {
	if sp.IsZero() {
		return false
	}
	if slices.Contains(scopes, sp) {
		return true
	}
	if sp.Kind == SponsorTeam {
		if inst := institutionOf(sp.ID); inst != "" {
			return slices.Contains(scopes, Sponsor{Kind: SponsorInstitution, ID: inst})
		}
	}
	return false
}

// scopeTitle returns the title of a team or institution, or ErrNotFound.
func scopeTitle(ctx context.Context, q querier, sp Sponsor) (string, error) {
	table := "teams"
	if sp.Kind == SponsorInstitution {
		table = "institutions"
	}
	var title string
	err := q.QueryRowContext(ctx, `SELECT title FROM `+table+` WHERE id = ?`, sp.ID).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return title, err
}

// Appoint makes someone an admin or approver until ends, or changes when
// their appointment ends. A person must have signed in. It returns
// ErrNotFound if there is no such person, team or institution, and
// ErrTooLong if ends is past the appointment limit.
func (s *Store) Appoint(ctx context.Context, a Actor, ap Appointment, byStaff bool) error {
	now := s.now()
	switch {
	case ap.Role != RoleAdmin && ap.Role != RoleApprover, ap.Kind != "person" && ap.Kind != "group", ap.Value == "",
		ap.Scope.IsZero() || !ap.Scope.valid(), ap.Role == RoleAdmin && ap.Scope.Kind != SponsorInstitution:
		return ErrInvalid
	case !ap.Ends.After(now):
		return ErrInvalid
	case s.appointmentLimit > 0 && ap.Ends.After(now.Add(s.appointmentLimit)):
		return ErrTooLong
	}
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := scopeTitle(ctx, t, ap.Scope)
		if err != nil {
			return err
		}
		if ap.Kind == "person" {
			var n int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM people WHERE principal = ?`, ap.Value).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return ErrNotFound
			}
		}
		if ap.Role == RoleAdmin {
			_, err = t.ExecContext(ctx, `INSERT INTO institution_admins (institution_id, kind, value, ends_at) VALUES (?,?,?,?)
				ON CONFLICT (institution_id, kind, value) DO UPDATE SET ends_at = excluded.ends_at`,
				ap.Scope.ID, ap.Kind, ap.Value, millis(ap.Ends))
		} else {
			_, err = t.ExecContext(ctx, `INSERT INTO approvers (scope_kind, scope_id, kind, value, by, by_name, by_staff, since, ends_at)
				VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT (scope_kind, scope_id, kind, value) DO UPDATE SET ends_at = excluded.ends_at,
				by = excluded.by, by_name = excluded.by_name, by_staff = excluded.by_staff,
				since = CASE WHEN approvers.ends_at > excluded.since THEN approvers.since ELSE excluded.since END`,
				ap.Scope.Kind, ap.Scope.ID, ap.Kind, ap.Value, a.Principal, a.Name, byStaff, millis(now), millis(ap.Ends))
		}
		if err != nil {
			return err
		}
		return s.audit(ctx, t, a, AppointmentMade, "", fmt.Sprintf("Made %s an %s of the %s %s until %s.", appointee(ap), ap.Role,
			ap.Scope.Kind, quote(title), ap.Ends.UTC().Format(time.DateOnly)),
			Fields{"Role": ap.Role, "Scope": ap.Scope.Kind, "ScopeID": ap.Scope.ID, "Title": title, "Kind": ap.Kind, "Value": ap.Value,
				"Ends": ap.Ends.UTC().Format(time.RFC3339)})
	})
}

func appointee(ap Appointment) string {
	if ap.Kind == "group" {
		return "the members of " + quote(ap.Value)
	}
	return ap.Value
}

// EndAppointment ends an admin's or approver's appointment now. It returns
// ErrNotFound if there is none.
func (s *Store) EndAppointment(ctx context.Context, a Actor, ap Appointment) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		var err error
		if ap.Role == RoleAdmin {
			err = execOne(ctx, t, ErrNotFound, `DELETE FROM institution_admins WHERE institution_id = ? AND kind = ? AND value = ?`,
				ap.Scope.ID, ap.Kind, ap.Value)
		} else {
			err = execOne(ctx, t, ErrNotFound, `DELETE FROM approvers WHERE scope_kind = ? AND scope_id = ? AND kind = ? AND value = ?`,
				ap.Scope.Kind, ap.Scope.ID, ap.Kind, ap.Value)
		}
		if err != nil {
			return err
		}
		title, err := scopeTitle(ctx, t, ap.Scope)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		return s.audit(ctx, t, a, AppointmentEnded, "", fmt.Sprintf("%s is no longer an %s of the %s %s.", appointee(ap), ap.Role,
			ap.Scope.Kind, quote(title)),
			Fields{"Role": ap.Role, "Scope": ap.Scope.Kind, "ScopeID": ap.Scope.ID, "Title": title, "Kind": ap.Kind, "Value": ap.Value})
	})
}

// SponsorOptions returns the teams a person is in, and the institutions of
// those teams: those they may ask to vouch for a machine.
func (s *Store) SponsorOptions(ctx context.Context, principal string) ([]SponsorOption, error) {
	var out []SponsorOption
	insts := map[string]bool{}
	err := each(ctx, s.read, func(scan func(...any) error) error {
		o := SponsorOption{Sponsor: Sponsor{Kind: SponsorTeam}}
		var instTitle string
		if err := scan(&o.ID, &o.Title, &o.InstitutionID, &instTitle); err != nil {
			return err
		}
		out = append(out, o)
		if o.InstitutionID != "" && !insts[o.InstitutionID] {
			insts[o.InstitutionID] = true
			out = append(out, SponsorOption{Sponsor: Sponsor{Kind: SponsorInstitution, ID: o.InstitutionID}, Title: instTitle})
		}
		return nil
	}, `SELECT t.id, t.title, t.institution_id, COALESCE(i.title, '') FROM teams t JOIN team_members m ON m.team_id = t.id
		LEFT JOIN institutions i ON i.id = t.institution_id WHERE m.principal = ? ORDER BY t.title_key`, principal)
	return out, err
}

// mayAsk returns the title of a sponsor that the owner may ask: a team they
// are in, or the institution of one. It returns ErrNotMember otherwise.
func mayAsk(ctx context.Context, q querier, owner string, sp Sponsor) (string, error) {
	var title string
	var err error
	switch sp.Kind {
	case SponsorTeam:
		err = q.QueryRowContext(ctx, `SELECT t.title FROM teams t JOIN team_members m ON m.team_id = t.id WHERE t.id = ? AND m.principal = ?`,
			sp.ID, owner).Scan(&title)
	case SponsorInstitution:
		err = q.QueryRowContext(ctx, `SELECT i.title FROM institutions i WHERE i.id = ?1 AND EXISTS (SELECT 1 FROM teams t
			JOIN team_members m ON m.team_id = t.id WHERE t.institution_id = ?1 AND m.principal = ?2)`, sp.ID, owner).Scan(&title)
	default:
		return "", nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotMember
	}
	return title, err
}

// MaySponsor reports, as an error, whether an owner may ask sp to vouch for
// a machine: nil, or ErrNotMember.
func (s *Store) MaySponsor(ctx context.Context, owner string, sp Sponsor) error {
	_, err := mayAsk(ctx, s.read, owner, sp)
	return err
}

// TeamInstitution returns the institution of a team, "" if none.
func (s *Store) TeamInstitution(ctx context.Context, teamID string) (string, error) {
	var inst string
	err := s.read.QueryRowContext(ctx, `SELECT institution_id FROM teams WHERE id = ?`, teamID).Scan(&inst)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return inst, err
}

// MachineSponsors returns every team and institution whose approvers may
// unenroll a machine.
func (s *Store) MachineSponsors(ctx context.Context, hostID string) ([]Sponsor, error) {
	var out []Sponsor
	err := each(ctx, s.read, func(scan func(...any) error) error {
		var sp Sponsor
		if err := scan(&sp.Kind, &sp.ID); err != nil {
			return err
		}
		out = append(out, sp)
		return nil
	}, `SELECT kind, scope_id FROM machine_sponsors WHERE host_id = ? ORDER BY since, kind, scope_id`, hostID)
	return out, err
}

// addSponsors records that sp, and the institution of a team, may unenroll a
// machine.
func addSponsors(ctx context.Context, t *sql.Tx, hostID string, sp Sponsor, now int64) error {
	if sp.IsZero() {
		return nil
	}
	if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO machine_sponsors (host_id, kind, scope_id, since) VALUES (?,?,?,?)`,
		hostID, sp.Kind, sp.ID, now); err != nil {
		return err
	}
	if sp.Kind != SponsorTeam {
		return nil
	}
	_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO machine_sponsors (host_id, kind, scope_id, since)
		SELECT ?, 'institution', institution_id, ? FROM teams WHERE id = ? AND institution_id != ''`, hostID, now, sp.ID)
	return err
}

// sponsored starts a machine that sp vouched for: it may unenroll it, and the
// machine counts toward the team, or toward the owner's one team in the
// institution.
func (s *Store) sponsored(ctx context.Context, t *sql.Tx, a Actor, h *Host, sp Sponsor) error {
	if sp.IsZero() {
		return nil
	}
	now := millis(s.now())
	if err := addSponsors(ctx, t, h.ID, sp, now); err != nil {
		return err
	}
	team := sp.ID
	if sp.Kind == SponsorInstitution {
		var teams []string
		err := each(ctx, t, func(scan func(...any) error) error {
			var id string
			if err := scan(&id); err != nil {
				return err
			}
			teams = append(teams, id)
			return nil
		}, `SELECT t.id FROM teams t JOIN team_members m ON m.team_id = t.id WHERE t.institution_id = ? AND m.principal = ?`, sp.ID, h.Owner)
		if err != nil {
			return err
		}
		if len(teams) != 1 {
			return nil
		}
		team = teams[0]
	}
	title, err := teamTitle(ctx, t, team)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.putMachineTeam(ctx, t, a, h.ID, team, title, now)
}

// putMachineTeam makes a machine count toward a team, or none, from now.
func (s *Store) putMachineTeam(ctx context.Context, t *sql.Tx, a Actor, hostID, teamID, title string, ms int64) error {
	var was string
	err := t.QueryRowContext(ctx, `SELECT team_id FROM machine_teams WHERE host_id = ?`, hostID).Scan(&was)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if was == teamID && err == nil {
		return nil
	}
	if _, err := t.ExecContext(ctx, `UPDATE machine_team_history SET to_ms = ? WHERE host_id = ? AND to_ms = 0`, ms, hostID); err != nil {
		return err
	}
	if teamID != "" {
		if _, err := t.ExecContext(ctx, `INSERT INTO machine_team_history (host_id, team_id, from_ms) VALUES (?,?,?)
			ON CONFLICT (host_id, from_ms) DO UPDATE SET team_id = excluded.team_id, to_ms = 0`, hostID, teamID, ms); err != nil {
			return err
		}
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO machine_teams (host_id, team_id, since, changed_at) VALUES (?,?,?,?)
		ON CONFLICT (host_id) DO UPDATE SET team_id = excluded.team_id, since = excluded.since, changed_at = excluded.changed_at`,
		hostID, teamID, ms, ms); err != nil {
		return err
	}
	text := fmt.Sprintf("Made the machine count toward the team %s.", quote(title))
	if teamID == "" {
		text = "Made the machine count toward no team."
	}
	return s.audit(ctx, t, a, MachineTeamChanged, hostID, text, Fields{"Team": teamID, "Title": title, "Previous": was})
}

// AskSponsor asks sp to vouch for a machine that waits for approval, in place
// of whoever it asked before; the zero Sponsor leaves it to staff. Only its
// owner asks. It returns ErrState if the machine does not wait, and
// ErrNotMember if the owner may not ask sp.
func (s *Store) AskSponsor(ctx context.Context, a Actor, hostID string, sp Sponsor) error {
	if !sp.valid() {
		return ErrInvalid
	}
	return s.tx(ctx, func(t *sql.Tx) error {
		h, err := hostBy(ctx, t, `id = ? AND state = 'awaiting'`, hostID)
		if errors.Is(err, ErrNotFound) {
			return ErrState
		}
		if err != nil {
			return err
		}
		title, err := mayAsk(ctx, t, h.Owner, sp)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE hosts SET sponsor_kind = ?, sponsor_id = ? WHERE id = ?`, sp.Kind, sp.ID, hostID); err != nil {
			return err
		}
		text := "Asked staff to approve the machine."
		if !sp.IsZero() {
			text = fmt.Sprintf("Asked the %s %s to approve the machine.", sp.Kind, quote(title))
		}
		return s.audit(ctx, t, a, MachineSponsorAsked, hostID, text, Fields{"Sponsor": sp.Kind, "SponsorID": sp.ID, "Title": title})
	})
}

// Unenroll sends an approved machine back to wait for a new approval, from
// staff unless its owner asks a team or institution. It stops counting
// toward its team, and those that vouched for it no longer hold it. It
// returns ErrState if the machine is not approved.
func (s *Store) Unenroll(ctx context.Context, a Actor, hostID string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		now := millis(s.now())
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET state = 'awaiting', asked_at = ?, sponsor_kind = '', sponsor_id = ''
			WHERE id = ? AND state = 'active'`, now, hostID); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM machine_sponsors WHERE host_id = ?`, hostID); err != nil {
			return err
		}
		if err := s.endMachineTeam(ctx, t, a, now, hostID); err != nil {
			return err
		}
		return s.audit(ctx, t, a, MachineUnenrolled, hostID, "It waits for a new approval.", nil)
	})
}

// sponsorsLeft hands to staff the machines that a team or institution that
// is going away vouched for. They stay in.
func sponsorsLeft(ctx context.Context, t *sql.Tx, sp Sponsor) error {
	if _, err := t.ExecContext(ctx, `UPDATE hosts SET sponsor_kind = '', sponsor_id = '' WHERE sponsor_kind = ? AND sponsor_id = ?`,
		sp.Kind, sp.ID); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM approvers WHERE scope_kind = ? AND scope_id = ?`, sp.Kind, sp.ID)
	return err
}

// teamLeftInstitution moves with a team the machines it holds for the
// institution it left: they now stay with the team, and the institution may
// still unenroll them. Approvers that the institution's admins gave the team
// end.
func teamLeftInstitution(ctx context.Context, t *sql.Tx, teamID, institutionID string, now int64) error {
	held := `SELECT h.id FROM hosts h JOIN machine_teams m ON m.host_id = h.id
		WHERE m.team_id = ?1 AND h.sponsor_kind = 'institution' AND h.sponsor_id = ?2`
	if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO machine_sponsors (host_id, kind, scope_id, since)
		SELECT id, 'team', ?1, ?3 FROM (`+held+`)`, teamID, institutionID, now); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE hosts SET sponsor_kind = 'team', sponsor_id = ?1 WHERE id IN (`+held+`)`, teamID, institutionID); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM approvers WHERE scope_kind = 'team' AND scope_id = ? AND by_staff = 0`, teamID)
	return err
}

// teamJoinedInstitution lets an institution that a team joined unenroll the
// machines that the team holds. Machines that nobody vouched for are not
// held, though they count toward the team.
func teamJoinedInstitution(ctx context.Context, t *sql.Tx, teamID, institutionID string, now int64) error {
	_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO machine_sponsors (host_id, kind, scope_id, since)
		SELECT h.id, 'institution', ?2, ?3 FROM hosts h WHERE h.state = 'active' AND h.sponsor_kind = 'team' AND h.sponsor_id = ?1`,
		teamID, institutionID, now)
	return err
}

// mayMoveSponsored returns ErrSponsored if a machine that a team or
// institution vouched for would leave it for teamID. A team is in the
// institution if its institution_id names it.
func mayMoveSponsored(ctx context.Context, t *sql.Tx, sp Sponsor, teamID string) error {
	switch sp.Kind {
	case SponsorTeam:
		return cond(teamID != sp.ID, ErrSponsored)
	case SponsorInstitution:
		if teamID == "" {
			return ErrSponsored
		}
		var inst string
		if err := t.QueryRowContext(ctx, `SELECT institution_id FROM teams WHERE id = ?`, teamID).Scan(&inst); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return cond(inst != sp.ID, ErrSponsored)
	}
	return nil
}

// staffMoved makes the team that staff moved a sponsored machine to its
// sponsor, which its approvers, and those of its institution, may unenroll
// too. A machine that staff took out of every team is theirs.
func staffMoved(ctx context.Context, t *sql.Tx, hostID, teamID string, now int64) error {
	if teamID == "" {
		_, err := t.ExecContext(ctx, `UPDATE hosts SET sponsor_kind = '', sponsor_id = '' WHERE id = ?`, hostID)
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE hosts SET sponsor_kind = 'team', sponsor_id = ? WHERE id = ?`, teamID, hostID); err != nil {
		return err
	}
	return addSponsors(ctx, t, hostID, Sponsor{Kind: SponsorTeam, ID: teamID}, now)
}

// HostsSponsoredBy returns the approved machines that any of scopes vouched
// for, or holds now.
func (s *Store) HostsSponsoredBy(ctx context.Context, scopes []Sponsor) ([]*Host, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	pairs := make([][2]string, len(scopes))
	for i, sp := range scopes {
		pairs[i] = [2]string{sp.Kind, sp.ID}
	}
	return hostsWhere(ctx, s.read, `state = 'active' AND id IN (SELECT m.host_id FROM machine_sponsors m, json_each(?) j
		WHERE m.kind = json_extract(j.value, '$[0]') AND m.scope_id = json_extract(j.value, '$[1]'))`, toJSON(pairs))
}
