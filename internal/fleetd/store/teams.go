package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

// teamSchema holds teams, institutions, and which team each machine counts
// toward. The history tables are kept for good: hours stay with the team and
// institution of their time.
const teamSchema = `
CREATE TABLE IF NOT EXISTS teams (
	id             TEXT PRIMARY KEY,
	title          TEXT NOT NULL,
	title_key      TEXT NOT NULL UNIQUE,
	created_by     TEXT NOT NULL,
	created_name   TEXT NOT NULL,
	created_at     INTEGER NOT NULL,
	visible        INTEGER NOT NULL DEFAULT 0,
	institution_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS team_members (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id   TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
	principal TEXT NOT NULL,
	lead      INTEGER NOT NULL DEFAULT 0,
	since     INTEGER NOT NULL,
	UNIQUE (team_id, principal)
);
CREATE INDEX IF NOT EXISTS team_members_principal ON team_members(principal);
CREATE TABLE IF NOT EXISTS team_requests (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id   TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
	principal TEXT NOT NULL,
	note      TEXT NOT NULL,
	asked_at  INTEGER NOT NULL,
	UNIQUE (team_id, principal)
);
CREATE TABLE IF NOT EXISTS machine_teams (
	host_id    TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	team_id    TEXT NOT NULL,
	since      INTEGER NOT NULL,
	changed_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS machine_teams_team ON machine_teams(team_id);
CREATE TABLE IF NOT EXISTS machine_team_history (
	host_id TEXT NOT NULL,
	team_id TEXT NOT NULL,
	from_ms INTEGER NOT NULL,
	to_ms   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (host_id, from_ms)
);
CREATE INDEX IF NOT EXISTS machine_team_history_to ON machine_team_history(to_ms);
CREATE TABLE IF NOT EXISTS institutions (
	id           TEXT PRIMARY KEY,
	title        TEXT NOT NULL,
	title_key    TEXT NOT NULL UNIQUE,
	created_by   TEXT NOT NULL,
	created_name TEXT NOT NULL,
	created_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS institution_admins (
	institution_id TEXT NOT NULL REFERENCES institutions(id) ON DELETE CASCADE,
	kind           TEXT NOT NULL CHECK (kind IN ('person', 'group')),
	value          TEXT NOT NULL,
	PRIMARY KEY (institution_id, kind, value)
);
CREATE TABLE IF NOT EXISTS institution_requests (
	team_id        TEXT PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
	institution_id TEXT NOT NULL REFERENCES institutions(id) ON DELETE CASCADE,
	asked_by       TEXT NOT NULL,
	asked_name     TEXT NOT NULL,
	note           TEXT NOT NULL,
	asked_at       INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS team_institution_history (
	team_id        TEXT NOT NULL,
	institution_id TEXT NOT NULL,
	from_ms        INTEGER NOT NULL,
	to_ms          INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (team_id, from_ms)
);
`

// Errors of teams and institutions that callers tell apart.
var (
	ErrNameTaken  = errors.New("the name is taken")
	ErrMember     = errors.New("already a member")
	ErrNotMember  = errors.New("not a member")
	ErrInstituted = errors.New("the team is already in an institution")
)

// TooSoonError refuses a change of a machine's team before Until.
type TooSoonError struct{ Until time.Time }

func (e *TooSoonError) Error() string {
	return "the machine's team changed lately; it can change again after " + e.Until.UTC().Format(time.RFC3339)
}

// MaxHiddenTeams is how many teams that are not yet visible a person may have
// created.
const MaxHiddenTeams = 5

// Team is a group of people whose machines count together.
type Team struct {
	ID            string
	Title         string
	CreatedBy     Actor
	CreatedAt     time.Time
	Visible       bool
	InstitutionID string // "" if none
	Machines      int    // that count toward it now
}

// TeamMember is somebody in a team. ID names them in the team without their
// principal.
type TeamMember struct {
	ID        int64
	Principal string
	Lead      bool
	Since     time.Time
	Machines  int // theirs that count toward the team now
}

// TeamRequest is somebody asking to join a team.
type TeamRequest struct {
	ID        int64
	TeamID    string
	Principal string
	Note      string
	AskedAt   time.Time
}

// MachineTeam is the team a machine counts toward, if any, and when its owner
// last chose.
type MachineTeam struct {
	TeamID    string // "" for none
	Since     time.Time
	ChangedAt time.Time
}

// Institution is a university, laboratory or company whose teams count
// together.
type Institution struct {
	ID        string
	Title     string
	CreatedBy Actor
	CreatedAt time.Time
	People    []string // principals of its admins
	Groups    []string // groups whose members are its admins
}

// InstitutionRequest is a team asking to join an institution.
type InstitutionRequest struct {
	TeamID        string
	InstitutionID string
	AskedBy       Actor
	Note          string
	AskedAt       time.Time
}

// CountingSpan is a time in which a machine counted toward a team, and that
// team toward an institution ("" for none).
type CountingSpan struct {
	HostID        string
	TeamID        string
	InstitutionID string
	From, To      time.Time
}

// titleKey is what two titles must not share.
func titleKey(title string) string { return strings.ToLower(strings.Join(strings.Fields(title), " ")) }

const teamColumns = `t.id, t.title, t.created_by, t.created_name, t.created_at, t.visible, t.institution_id,
	(SELECT COUNT(*) FROM machine_teams m WHERE m.team_id = t.id)`

func scanTeams(rows *sql.Rows, err error) ([]*Team, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*Team{}
	for rows.Next() {
		var x Team
		var created int64
		if err := rows.Scan(&x.ID, &x.Title, &x.CreatedBy.Principal, &x.CreatedBy.Name, &created, &x.Visible, &x.InstitutionID,
			&x.Machines); err != nil {
			return nil, err
		}
		x.CreatedAt = fromMillis(created)
		out = append(out, &x)
	}
	return out, rows.Err()
}

// Teams returns every team, by title.
func (s *Store) Teams(ctx context.Context) ([]*Team, error) {
	return scanTeams(s.read.QueryContext(ctx, `SELECT `+teamColumns+` FROM teams t ORDER BY t.title_key`))
}

// Team returns one team, or ErrNotFound.
func (s *Store) Team(ctx context.Context, id string) (*Team, error) {
	found, err := scanTeams(s.read.QueryContext(ctx, `SELECT `+teamColumns+` FROM teams t WHERE t.id = ?`, id))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return found[0], nil
}

// Memberships returns the teams that a person is in, and whether they lead
// each.
func (s *Store) Memberships(ctx context.Context, principal string) (map[string]bool, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT team_id, lead FROM team_members WHERE principal = ?`, principal)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		var lead bool
		if err := rows.Scan(&id, &lead); err != nil {
			return nil, err
		}
		out[id] = lead
	}
	return out, rows.Err()
}

// TeamMembers returns a team's members, leads first.
func (s *Store) TeamMembers(ctx context.Context, teamID string) ([]*TeamMember, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT tm.id, tm.principal, tm.lead, tm.since,
		(SELECT COUNT(*) FROM machine_teams m JOIN hosts h ON h.id = m.host_id WHERE m.team_id = tm.team_id AND h.owner = tm.principal)
		FROM team_members tm WHERE tm.team_id = ? ORDER BY tm.lead DESC, tm.since, tm.id`, teamID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*TeamMember{}
	for rows.Next() {
		var m TeamMember
		var since int64
		if err := rows.Scan(&m.ID, &m.Principal, &m.Lead, &since, &m.Machines); err != nil {
			return nil, err
		}
		m.Since = fromMillis(since)
		out = append(out, &m)
	}
	return out, rows.Err()
}

func scanTeamRequests(rows *sql.Rows, err error) ([]*TeamRequest, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*TeamRequest{}
	for rows.Next() {
		var r TeamRequest
		var at int64
		if err := rows.Scan(&r.ID, &r.TeamID, &r.Principal, &r.Note, &at); err != nil {
			return nil, err
		}
		r.AskedAt = fromMillis(at)
		out = append(out, &r)
	}
	return out, rows.Err()
}

const teamRequestColumns = `id, team_id, principal, note, asked_at`

// TeamRequests returns those asking to join a team, oldest first.
func (s *Store) TeamRequests(ctx context.Context, teamID string) ([]*TeamRequest, error) {
	return scanTeamRequests(s.read.QueryContext(ctx, `SELECT `+teamRequestColumns+` FROM team_requests WHERE team_id = ? ORDER BY asked_at, id`, teamID))
}

// RequestsOf returns the teams that a person asked to join.
func (s *Store) RequestsOf(ctx context.Context, principal string) ([]*TeamRequest, error) {
	return scanTeamRequests(s.read.QueryContext(ctx, `SELECT `+teamRequestColumns+` FROM team_requests WHERE principal = ? ORDER BY asked_at, id`, principal))
}

// CreateTeam makes a team that only its members and staff see until staff
// make it visible. Its creator is its lead. It returns ErrNameTaken if
// another team has the title, and ErrTooMany if the creator has
// MaxHiddenTeams teams that are not visible yet.
func (s *Store) CreateTeam(ctx context.Context, a Actor, title string) (*Team, error) {
	x := &Team{ID: secret.ID("t-"), Title: title, CreatedBy: Actor{Principal: a.Principal, Name: a.Name}, CreatedAt: fromMillis(millis(s.now()))}
	err := s.tx(ctx, func(t *sql.Tx) error {
		var hidden int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM teams WHERE created_by = ? AND visible = 0`, a.Principal).Scan(&hidden); err != nil {
			return err
		}
		if hidden >= MaxHiddenTeams {
			return ErrTooMany
		}
		now := millis(x.CreatedAt)
		if _, err := t.ExecContext(ctx, `INSERT INTO teams (id, title, title_key, created_by, created_name, created_at) VALUES (?,?,?,?,?,?)`,
			x.ID, title, titleKey(title), a.Principal, a.Name, now); err != nil {
			if isUnique(err) {
				return ErrNameTaken
			}
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO team_members (team_id, principal, lead, since) VALUES (?,?,1,?)`, x.ID, a.Principal, now); err != nil {
			return err
		}
		return s.audit(ctx, t, a, TeamCreated, "", fmt.Sprintf("Created the team %s.", quote(title)), Fields{"Team": x.ID, "Title": title})
	})
	if err != nil {
		return nil, err
	}
	return x, nil
}

// teamTitle returns a team's title, or ErrNotFound.
func teamTitle(ctx context.Context, t *sql.Tx, id string) (string, error) {
	var title string
	err := t.QueryRowContext(ctx, `SELECT title FROM teams WHERE id = ?`, id).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return title, err
}

// personName returns the name a person last signed in with, if known.
func personName(ctx context.Context, t *sql.Tx, principal string) (string, error) {
	var who string
	if err := t.QueryRowContext(ctx, `SELECT name FROM people WHERE principal = ?`, principal).Scan(&who); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return who, nil
}

// SetTeamVisible shows a team to everybody and ranks it, or hides it again.
func (s *Store) SetTeamVisible(ctx context.Context, a Actor, teamID string, visible bool) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := teamTitle(ctx, t, teamID)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE teams SET visible = ? WHERE id = ? AND visible != ?`, visible, teamID, visible)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		e, text := TeamShown, "Made the team %s visible."
		if !visible {
			e, text = TeamHidden, "Hid the team %s."
		}
		return s.audit(ctx, t, a, e, "", fmt.Sprintf(text, quote(title)), Fields{"Team": teamID, "Title": title})
	})
}

// AskToJoin asks a team's leads to let a in. Asking again replaces the note.
// It returns ErrMember if a is in the team already.
func (s *Store) AskToJoin(ctx context.Context, a Actor, teamID, note string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := teamTitle(ctx, t, teamID)
		if err != nil {
			return err
		}
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_members WHERE team_id = ? AND principal = ?`, teamID, a.Principal).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrMember
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO team_requests (team_id, principal, note, asked_at) VALUES (?,?,?,?)
			ON CONFLICT (team_id, principal) DO UPDATE SET note = excluded.note, asked_at = excluded.asked_at`,
			teamID, a.Principal, note, millis(s.now())); err != nil {
			return err
		}
		return s.audit(ctx, t, a, TeamAsked, "", fmt.Sprintf("Asked to join the team %s.", quote(title)), Fields{"Team": teamID, "Title": title})
	})
}

// WithdrawRequest takes back a's request to join a team, or returns
// ErrNotFound.
func (s *Store) WithdrawRequest(ctx context.Context, a Actor, teamID string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := teamTitle(ctx, t, teamID)
		if err != nil {
			return err
		}
		if err := execOne(ctx, t, ErrNotFound, `DELETE FROM team_requests WHERE team_id = ? AND principal = ?`, teamID, a.Principal); err != nil {
			return err
		}
		return s.audit(ctx, t, a, TeamWithdrawn, "", fmt.Sprintf("Withdrew the request to join the team %s.", quote(title)),
			Fields{"Team": teamID, "Title": title})
	})
}

// DecideTeamRequest lets the person who made a request into the team, or
// turns them down. It returns ErrNotFound if the team has no such request.
func (s *Store) DecideTeamRequest(ctx context.Context, a Actor, teamID string, request int64, accept bool) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := teamTitle(ctx, t, teamID)
		if err != nil {
			return err
		}
		var who string
		err = t.QueryRowContext(ctx, `DELETE FROM team_requests WHERE id = ? AND team_id = ? RETURNING principal`, request, teamID).Scan(&who)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		name, err := personName(ctx, t, who)
		if err != nil {
			return err
		}
		f := Fields{"Team": teamID, "Title": title, "Person": who, "Name": name}
		if !accept {
			return s.audit(ctx, t, a, TeamDeclined, "", fmt.Sprintf("Turned down %s (%s) for the team %s.", quote(name), who, quote(title)), f)
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO team_members (team_id, principal, lead, since) VALUES (?,?,0,?)
			ON CONFLICT (team_id, principal) DO NOTHING`, teamID, who, millis(s.now())); err != nil {
			return err
		}
		return s.audit(ctx, t, a, TeamJoined, "", fmt.Sprintf("Let %s (%s) into the team %s.", quote(name), who, quote(title)), f)
	})
}

// dropMachines stops the machines of a person counting toward a team.
func (s *Store) dropMachines(ctx context.Context, t *sql.Tx, teamID, principal string, now int64) error {
	if _, err := t.ExecContext(ctx, `UPDATE machine_team_history SET to_ms = ? WHERE to_ms = 0 AND team_id = ?
		AND host_id IN (SELECT id FROM hosts WHERE owner = ?)`, now, teamID, principal); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `UPDATE machine_teams SET team_id = '', since = ? WHERE team_id = ?
		AND host_id IN (SELECT id FROM hosts WHERE owner = ?)`, now, teamID, principal)
	return err
}

// LeaveTeam takes a out of a team. Their machines stop counting toward it.
// It returns ErrNotMember if they are not in it.
func (s *Store) LeaveTeam(ctx context.Context, a Actor, teamID string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := teamTitle(ctx, t, teamID)
		if err != nil {
			return err
		}
		if err := execOne(ctx, t, ErrNotMember, `DELETE FROM team_members WHERE team_id = ? AND principal = ?`, teamID, a.Principal); err != nil {
			return err
		}
		if err := s.dropMachines(ctx, t, teamID, a.Principal, millis(s.now())); err != nil {
			return err
		}
		return s.audit(ctx, t, a, TeamLeft, "", fmt.Sprintf("Left the team %s.", quote(title)), Fields{"Team": teamID, "Title": title})
	})
}

// RemoveTeamMember takes a member out of a team. Their machines stop
// counting toward it. It returns ErrNotFound if the team has no such member.
func (s *Store) RemoveTeamMember(ctx context.Context, a Actor, teamID string, member int64) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := teamTitle(ctx, t, teamID)
		if err != nil {
			return err
		}
		var who string
		err = t.QueryRowContext(ctx, `DELETE FROM team_members WHERE id = ? AND team_id = ? RETURNING principal`, member, teamID).Scan(&who)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := s.dropMachines(ctx, t, teamID, who, millis(s.now())); err != nil {
			return err
		}
		name, err := personName(ctx, t, who)
		if err != nil {
			return err
		}
		return s.audit(ctx, t, a, TeamRemoved, "", fmt.Sprintf("Removed %s (%s) from the team %s.", quote(name), who, quote(title)),
			Fields{"Team": teamID, "Title": title, "Person": who, "Name": name})
	})
}

// SetTeamLead makes a member a lead of the team, or no longer one. It
// returns ErrNotFound if the team has no such member.
func (s *Store) SetTeamLead(ctx context.Context, a Actor, teamID string, member int64, lead bool) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		title, err := teamTitle(ctx, t, teamID)
		if err != nil {
			return err
		}
		var who string
		var was bool
		err = t.QueryRowContext(ctx, `SELECT principal, lead FROM team_members WHERE id = ? AND team_id = ?`, member, teamID).Scan(&who, &was)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || was == lead {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE team_members SET lead = ? WHERE id = ?`, lead, member); err != nil {
			return err
		}
		name, err := personName(ctx, t, who)
		if err != nil {
			return err
		}
		text := "Made %s (%s) a lead of the team %s."
		if !lead {
			text = "Made %s (%s) no longer a lead of the team %s."
		}
		return s.audit(ctx, t, a, TeamLead, "", fmt.Sprintf(text, quote(name), who, quote(title)),
			Fields{"Team": teamID, "Title": title, "Person": who, "Name": name, "Lead": lead})
	})
}

// MachineTeam returns what a machine counts toward. A machine that never
// had a team has the zero value.
func (s *Store) MachineTeam(ctx context.Context, hostID string) (MachineTeam, error) {
	var m MachineTeam
	var since, changed int64
	err := s.read.QueryRowContext(ctx, `SELECT team_id, since, changed_at FROM machine_teams WHERE host_id = ?`, hostID).Scan(&m.TeamID, &since, &changed)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineTeam{}, nil
	}
	m.Since, m.ChangedAt = fromMillis(since), fromMillis(changed)
	return m, err
}

// MachineTeams returns what the machines of an owner count toward, by
// machine. Machines that never had a team are left out.
func (s *Store) MachineTeams(ctx context.Context, owner string) (map[string]MachineTeam, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT m.host_id, m.team_id, m.since, m.changed_at FROM machine_teams m
		JOIN hosts h ON h.id = m.host_id WHERE h.owner = ?`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]MachineTeam{}
	for rows.Next() {
		var id string
		var m MachineTeam
		var since, changed int64
		if err := rows.Scan(&id, &m.TeamID, &since, &changed); err != nil {
			return nil, err
		}
		m.Since, m.ChangedAt = fromMillis(since), fromMillis(changed)
		out[id] = m
	}
	return out, rows.Err()
}

// SetMachineTeam makes a machine count toward a team from now, or toward
// none if teamID is "". Its owner must be in the team. Unless anyTime, it
// returns a TooSoonError within wait of the last choice. It returns
// ErrNotFound if there is no such machine or team, and ErrNotMember if the
// owner is not in the team.
func (s *Store) SetMachineTeam(ctx context.Context, a Actor, hostID, teamID string, wait time.Duration, anyTime bool) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		var owner, label string
		err := t.QueryRowContext(ctx, `SELECT owner, label FROM hosts WHERE id = ?`, hostID).Scan(&owner, &label)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		title := ""
		if teamID != "" {
			if title, err = teamTitle(ctx, t, teamID); err != nil {
				return err
			}
			var n int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_members WHERE team_id = ? AND principal = ?`, teamID, owner).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return ErrNotMember
			}
		}
		var was string
		var changed int64
		err = t.QueryRowContext(ctx, `SELECT team_id, changed_at FROM machine_teams WHERE host_id = ?`, hostID).Scan(&was, &changed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if was == teamID {
			return nil
		}
		now := s.now()
		if until := fromMillis(changed).Add(wait); changed != 0 && !anyTime && now.Before(until) {
			return &TooSoonError{Until: until}
		}
		ms := millis(now)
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
	})
}

// Institutions.

// scanInstitutions reads one institution, or all if id is "".
func scanInstitutions(ctx context.Context, q *sql.DB, id string) ([]*Institution, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, title, created_by, created_name, created_at FROM institutions
		WHERE ?1 = '' OR id = ?1 ORDER BY title_key`, id)
	if err != nil {
		return nil, err
	}
	out := []*Institution{}
	byID := map[string]*Institution{}
	for rows.Next() {
		var x Institution
		var created int64
		if err := rows.Scan(&x.ID, &x.Title, &x.CreatedBy.Principal, &x.CreatedBy.Name, &created); err != nil {
			_ = rows.Close()
			return nil, err
		}
		x.CreatedAt, x.People, x.Groups = fromMillis(created), []string{}, []string{}
		out = append(out, &x)
		byID[x.ID] = &x
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	admins, err := q.QueryContext(ctx, `SELECT institution_id, kind, value FROM institution_admins ORDER BY value`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = admins.Close() }()
	for admins.Next() {
		var id, kind, value string
		if err := admins.Scan(&id, &kind, &value); err != nil {
			return nil, err
		}
		if x := byID[id]; x != nil && kind == "person" {
			x.People = append(x.People, value)
		} else if x != nil {
			x.Groups = append(x.Groups, value)
		}
	}
	return out, admins.Err()
}

// Institutions returns every institution, by title.
func (s *Store) Institutions(ctx context.Context) ([]*Institution, error) {
	return scanInstitutions(ctx, s.read, "")
}

// Institution returns one institution, or ErrNotFound.
func (s *Store) Institution(ctx context.Context, id string) (*Institution, error) {
	found, err := scanInstitutions(ctx, s.read, id)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return found[0], nil
}

// IsAdmin reports whether a person, with the groups they signed in with, is
// an admin of the institution.
func (x *Institution) IsAdmin(principal string, groups []string) bool {
	return slices.Contains(x.People, principal) || slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(x.Groups, g) })
}

// setAdmins replaces an institution's admins. Every person must have signed
// in; it returns ErrNotFound otherwise.
func setAdmins(ctx context.Context, t *sql.Tx, id string, people, groups []string) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM institution_admins WHERE institution_id = ?`, id); err != nil {
		return err
	}
	for _, p := range people {
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM people WHERE principal = ?`, p).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO institution_admins (institution_id, kind, value) VALUES (?, 'person', ?)`, id, p); err != nil {
			return err
		}
	}
	for _, g := range groups {
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO institution_admins (institution_id, kind, value) VALUES (?, 'group', ?)`, id, g); err != nil {
			return err
		}
	}
	return nil
}

// CreateInstitution makes an institution with its admins. It returns
// ErrNameTaken if another has the title, and ErrNotFound if one of the people
// never signed in.
func (s *Store) CreateInstitution(ctx context.Context, a Actor, title string, people, groups []string) (*Institution, error) {
	x := &Institution{ID: secret.ID("i-"), Title: title, CreatedBy: Actor{Principal: a.Principal, Name: a.Name},
		CreatedAt: fromMillis(millis(s.now())), People: people, Groups: groups}
	err := s.tx(ctx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO institutions (id, title, title_key, created_by, created_name, created_at) VALUES (?,?,?,?,?,?)`,
			x.ID, title, titleKey(title), a.Principal, a.Name, millis(x.CreatedAt)); err != nil {
			if isUnique(err) {
				return ErrNameTaken
			}
			return err
		}
		if err := setAdmins(ctx, t, x.ID, people, groups); err != nil {
			return err
		}
		return s.audit(ctx, t, a, InstitutionCreated, "", fmt.Sprintf("Created the institution %s.", quote(title)),
			Fields{"Institution": x.ID, "Title": title, "People": people, "Groups": groups})
	})
	if err != nil {
		return nil, err
	}
	return x, nil
}

// SetInstitutionAdmins replaces an institution's admins. It returns
// ErrNotFound if there is no such institution or one of the people never
// signed in.
func (s *Store) SetInstitutionAdmins(ctx context.Context, a Actor, id string, people, groups []string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		var title string
		err := t.QueryRowContext(ctx, `SELECT title FROM institutions WHERE id = ?`, id).Scan(&title)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := setAdmins(ctx, t, id, people, groups); err != nil {
			return err
		}
		return s.audit(ctx, t, a, InstitutionAdmins, "", fmt.Sprintf("Changed the admins of the institution %s.", quote(title)),
			Fields{"Institution": id, "Title": title, "People": people, "Groups": groups})
	})
}

func scanInstitutionRequests(rows *sql.Rows, err error) ([]*InstitutionRequest, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*InstitutionRequest{}
	for rows.Next() {
		var r InstitutionRequest
		var at int64
		if err := rows.Scan(&r.TeamID, &r.InstitutionID, &r.AskedBy.Principal, &r.AskedBy.Name, &r.Note, &at); err != nil {
			return nil, err
		}
		r.AskedAt = fromMillis(at)
		out = append(out, &r)
	}
	return out, rows.Err()
}

const institutionRequestColumns = `team_id, institution_id, asked_by, asked_name, note, asked_at`

// InstitutionRequests returns the teams asking to join an institution, oldest
// first.
func (s *Store) InstitutionRequests(ctx context.Context, institutionID string) ([]*InstitutionRequest, error) {
	return scanInstitutionRequests(s.read.QueryContext(ctx, `SELECT `+institutionRequestColumns+` FROM institution_requests
		WHERE institution_id = ? ORDER BY asked_at, team_id`, institutionID))
}

// TeamInstitutionRequest returns a team's request to join an institution, or
// ErrNotFound.
func (s *Store) TeamInstitutionRequest(ctx context.Context, teamID string) (*InstitutionRequest, error) {
	found, err := scanInstitutionRequests(s.read.QueryContext(ctx, `SELECT `+institutionRequestColumns+` FROM institution_requests
		WHERE team_id = ?`, teamID))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return found[0], nil
}

// AskInstitution asks an institution's admins to take a team in. It replaces
// a request the team made before. It returns ErrInstituted if the team is in
// an institution, and ErrNotFound if there is no such team or institution.
func (s *Store) AskInstitution(ctx context.Context, a Actor, teamID, institutionID, note string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		var title, in string
		err := t.QueryRowContext(ctx, `SELECT title, institution_id FROM teams WHERE id = ?`, teamID).Scan(&title, &in)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if in != "" {
			return ErrInstituted
		}
		var name string
		err = t.QueryRowContext(ctx, `SELECT title FROM institutions WHERE id = ?`, institutionID).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO institution_requests (team_id, institution_id, asked_by, asked_name, note, asked_at)
			VALUES (?,?,?,?,?,?) ON CONFLICT (team_id) DO UPDATE SET institution_id = excluded.institution_id, asked_by = excluded.asked_by,
			asked_name = excluded.asked_name, note = excluded.note, asked_at = excluded.asked_at`,
			teamID, institutionID, a.Principal, a.Name, note, millis(s.now())); err != nil {
			return err
		}
		return s.audit(ctx, t, a, InstitutionAsked, "", fmt.Sprintf("Asked for the team %s to join the institution %s.", quote(title), quote(name)),
			Fields{"Team": teamID, "Title": title, "Institution": institutionID, "InstitutionTitle": name})
	})
}

// DecideInstitutionRequest takes a team that asked into the institution, or
// turns it down. It returns ErrNotFound if the team did not ask this
// institution.
func (s *Store) DecideInstitutionRequest(ctx context.Context, a Actor, institutionID, teamID string, accept bool) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrNotFound, `DELETE FROM institution_requests WHERE team_id = ? AND institution_id = ?`, teamID, institutionID); err != nil {
			return err
		}
		var title, name string
		if err := t.QueryRowContext(ctx, `SELECT t.title, i.title FROM teams t, institutions i WHERE t.id = ? AND i.id = ?`,
			teamID, institutionID).Scan(&title, &name); err != nil {
			return err
		}
		f := Fields{"Team": teamID, "Title": title, "Institution": institutionID, "InstitutionTitle": name}
		if !accept {
			return s.audit(ctx, t, a, InstitutionDeclined, "", fmt.Sprintf("Turned down the team %s for the institution %s.", quote(title), quote(name)), f)
		}
		// A request is made only by a team in no institution, and joining
		// removes its request, so the team is in none.
		now := millis(s.now())
		if err := execOne(ctx, t, ErrInstituted, `UPDATE teams SET institution_id = ? WHERE id = ? AND institution_id = ''`, institutionID, teamID); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO team_institution_history (team_id, institution_id, from_ms) VALUES (?,?,?)
			ON CONFLICT (team_id, from_ms) DO UPDATE SET institution_id = excluded.institution_id, to_ms = 0`, teamID, institutionID, now); err != nil {
			return err
		}
		return s.audit(ctx, t, a, InstitutionJoined, "", fmt.Sprintf("Took the team %s into the institution %s.", quote(title), quote(name)), f)
	})
}

// LeaveInstitution takes a team out of the institution it is in. It returns
// ErrNotFound if the team is not in institutionID.
func (s *Store) LeaveInstitution(ctx context.Context, a Actor, teamID, institutionID string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrNotFound, `UPDATE teams SET institution_id = '' WHERE id = ? AND institution_id = ? AND institution_id != ''`,
			teamID, institutionID); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE team_institution_history SET to_ms = ? WHERE team_id = ? AND to_ms = 0`, millis(s.now()), teamID); err != nil {
			return err
		}
		var title, name string
		if err := t.QueryRowContext(ctx, `SELECT t.title, i.title FROM teams t, institutions i WHERE t.id = ? AND i.id = ?`,
			teamID, institutionID).Scan(&title, &name); err != nil {
			return err
		}
		return s.audit(ctx, t, a, InstitutionLeft, "", fmt.Sprintf("Took the team %s out of the institution %s.", quote(title), quote(name)),
			Fields{"Team": teamID, "Title": title, "Institution": institutionID, "InstitutionTitle": name})
	})
}

// CountingSpans returns the times between from and to in which machines
// counted toward teams, split where a team joined or left an institution.
// Spans are cut to [from, to); a To that is zero means to.
func (s *Store) CountingSpans(ctx context.Context, from, to time.Time) ([]CountingSpan, error) {
	type span struct {
		id, other string
		from, to  int64
	}
	read := func(query string) (map[string][]span, error) {
		rows, err := s.read.QueryContext(ctx, query, millis(to), millis(from))
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		out := map[string][]span{}
		for rows.Next() {
			var x span
			if err := rows.Scan(&x.id, &x.other, &x.from, &x.to); err != nil {
				return nil, err
			}
			out[x.id] = append(out[x.id], x)
		}
		return out, rows.Err()
	}
	machines, err := read(`SELECT host_id, team_id, from_ms, to_ms FROM machine_team_history
		WHERE from_ms < ? AND (to_ms = 0 OR to_ms > ?) ORDER BY host_id, from_ms`)
	if err != nil {
		return nil, err
	}
	teams, err := read(`SELECT team_id, institution_id, from_ms, to_ms FROM team_institution_history
		WHERE from_ms < ? AND (to_ms = 0 OR to_ms > ?) ORDER BY team_id, from_ms`)
	if err != nil {
		return nil, err
	}
	lo, hi := millis(from), millis(to)
	end := func(x int64) int64 {
		if x == 0 {
			return hi
		}
		return min(x, hi)
	}
	out := []CountingSpan{}
	for _, list := range machines {
		for _, m := range list {
			a, b := max(m.from, lo), end(m.to)
			// Cut [a, b) at each institution span of the team; what no
			// span covers counts toward no institution.
			at := a
			for _, ti := range teams[m.other] {
				c, d := max(ti.from, a), min(end(ti.to), b)
				if c >= d {
					continue
				}
				if at < c {
					out = append(out, CountingSpan{HostID: m.id, TeamID: m.other, From: fromMillis(at), To: fromMillis(c)})
				}
				out = append(out, CountingSpan{HostID: m.id, TeamID: m.other, InstitutionID: ti.other, From: fromMillis(c), To: fromMillis(d)})
				at = d
			}
			if at < b {
				out = append(out, CountingSpan{HostID: m.id, TeamID: m.other, From: fromMillis(at), To: fromMillis(b)})
			}
		}
	}
	slices.SortFunc(out, func(x, y CountingSpan) int {
		if c := strings.Compare(x.HostID, y.HostID); c != 0 {
			return c
		}
		return x.From.Compare(y.From)
	})
	return out, nil
}
