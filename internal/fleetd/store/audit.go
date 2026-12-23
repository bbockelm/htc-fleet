package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Actor is who made a change.
type Actor struct {
	Principal string
	Name      string
	Peer      string // the network address, if it came over the network
}

// Service is the actor for what the service does by itself.
var Service = Actor{Principal: "service", Name: "this service"}

// Event is a kind of entry in the audit log.
type Event struct {
	// Name does not change once it is in use.
	Name string
	// Text follows the name of who did it.
	Text string
	// Routine entries may be deleted after some time. The others are kept.
	Routine bool
	// Outcome is "success", "failure" or "denied".
	Outcome string
}

// Outcomes of an event.
const (
	Success = "success"
	Failure = "failure"
	Denied  = "denied"
)

// The events that the service records.
var (
	MachineRequested  = Event{"fleet.machine.requested", "asked to add the machine", false, Success}
	MachineAuthorized = Event{"fleet.machine.authorized", "authorized the machine", false, Success}
	MachineRefused    = Event{"fleet.machine.refused", "refused a machine", false, Success}
	MachineRegistered = Event{"fleet.machine.registered", "registered the machine's key", false, Success}
	MachineApproved   = Event{"fleet.machine.approved", "approved the machine", false, Success}
	MachineDenied     = Event{"fleet.machine.denied", "turned the machine down", false, Success}
	MachineLapsed     = Event{"fleet.machine.lapsed", "dropped a machine whose approval period expired", false, Success}
	MachineRevoked    = Event{"fleet.machine.revoked", "revoked the machine", false, Success}
	MachineRenamed    = Event{"fleet.machine.renamed", "renamed the machine", false, Success}
	MachineSuspended  = Event{"fleet.machine.suspended", "suspended the machine", false, Success}
	MachineResumed    = Event{"fleet.machine.resumed", "resumed the machine", false, Success}
	MachineProfile    = Event{"fleet.machine.profile", "changed the profile", false, Success}
	MachineValues     = Event{"fleet.machine.values", "changed values", false, Success}
	SettingTested     = Event{"fleet.machine.tested", "tested a setting from the service", true, Success}

	MachineUnenrolled   = Event{"fleet.machine.unenrolled", "unenrolled the machine", false, Success}
	MachineSponsorAsked = Event{"fleet.machine.sponsor", "asked a team or institution to approve the machine", false, Success}
	AppointmentMade     = Event{"fleet.appointment.made", "appointed an admin or approver", false, Success}
	AppointmentEnded    = Event{"fleet.appointment.ended", "ended an appointment", false, Success}

	MachineAutoUpdateOn  = Event{"fleet.machine.auto_update_on", "let the machine update itself", false, Success}
	MachineAutoUpdateOff = Event{"fleet.machine.auto_update_off", "stopped the machine from updating itself", false, Success}
	MachineUpdateNow     = Event{"fleet.machine.update_now", "offered the machine the update of htc-zygote out of its turn", false, Success}

	ApprovalCreated      = Event{"fleet.approval.created", "approved a list of machines", false, Success}
	ApprovalWithdrawn    = Event{"fleet.approval.withdrawn", "withdrew a list of machines", false, Success}
	ApprovalKeyWithdrawn = Event{"fleet.approval.key_withdrawn", "took a machine off a list", false, Success}

	EnrollGranted        = Event{"fleet.grant.created", "gave a person a grant to add machines without approval", false, Success}
	EnrollGrantChanged   = Event{"fleet.grant.changed", "changed when a person's grant ends", false, Success}
	EnrollGrantWithdrawn = Event{"fleet.grant.withdrawn", "withdrew a person's grant", false, Success}

	EnrollmentStarted  = Event{"fleet.enrollment.started", "asked to join", true, Success}
	EnrollmentFinished = Event{"fleet.enrollment.finished", "joined", true, Success}
	EnrollmentAwaiting = Event{"fleet.enrollment.awaiting", "got its credentials and is waiting for staff approval", false, Success}
	EnrollmentLapsed   = Event{"fleet.enrollment.lapsed", "dropped a request that nobody answered", true, Success}

	SignedIn      = Event{"fleet.session.started", "signed in", true, Success}
	SignedOut     = Event{"fleet.session.ended", "signed out", true, Success}
	SignInRefused = Event{"fleet.session.refused", "could not sign in", true, Denied}

	ToolApproved = Event{"fleet.tool.approved", "let a command-line tool read machines as them", false, Success}
	ToolRefused  = Event{"fleet.tool.refused", "refused a command-line tool's request to read machines as them", true, Success}
	ToolToken    = Event{"fleet.tool.token", "gave a command-line tool an access token", true, Success}
	AppApproved  = Event{"fleet.app.approved", "let an app read machines as them", false, Success}
	AppRefused   = Event{"fleet.app.refused", "refused an app's request to read machines as them", true, Success}
	AppToken     = Event{"fleet.app.token", "gave an app an access token", true, Success}
	AppRevoked   = Event{"fleet.app.revoked", "ended an app's access to read machines as a person", false, Success}

	AccessRefused    = Event{"fleet.access.refused", "was refused", true, Denied}
	AssertionRefused = Event{"fleet.assertion.refused", "could not prove which machine it is", true, Denied}
	RefusalsOmitted  = Event{"fleet.audit.omitted", "left refusals out of this log because there were too many", true, Success}

	TokenMinted = Event{"fleet.token.minted", "got a pool token", true, Success}

	UpdateFound   = Event{"fleet.update.found", "found an update of htc-zygote", false, Success}
	UpdateOffered = Event{"fleet.update.offered", "offered an update of htc-zygote", true, Success}
	UpdateStopped = Event{"fleet.update.stopped", "stopped an update of htc-zygote", false, Success}
	UpdateResumed = Event{"fleet.update.resumed", "resumed an update of htc-zygote", false, Success}

	CommitAccepted = Event{"fleet.configuration.accepted", "accepted a commit", false, Success}
	CommitRefused  = Event{"fleet.configuration.refused", "refused a commit", false, Denied}

	NotificationTested     = Event{"fleet.notifications.tested", "sent a test message to Slack", true, Success}
	NotificationTestFailed = Event{"fleet.notifications.test_failed", "could not send a test message to Slack", true, Failure}

	JournalCut   = Event{"fleet.audit.journal_cut", "found its audit journal cut short or replaced", false, Failure}
	TrailBroken  = Event{"fleet.trail.broken", "found the machine's audit trail broken", false, Failure}
	TrailTrimmed = Event{"fleet.trail.trimmed", "removed the oldest records of the machine's audit trail to stay within the limit", true, Success}

	TeamCreated   = Event{"fleet.team.created", "created a team", false, Success}
	TeamShown     = Event{"fleet.team.shown", "made a team visible", false, Success}
	TeamHidden    = Event{"fleet.team.hidden", "hid a team", false, Success}
	TeamAsked     = Event{"fleet.team.asked", "asked to join a team", false, Success}
	TeamWithdrawn = Event{"fleet.team.withdrawn", "withdrew a request to join a team", false, Success}
	TeamJoined    = Event{"fleet.team.joined", "let a person into a team", false, Success}
	TeamDeclined  = Event{"fleet.team.declined", "turned down a person for a team", false, Success}
	TeamLeft      = Event{"fleet.team.left", "left a team", false, Success}
	TeamRemoved   = Event{"fleet.team.removed", "removed a person from a team", false, Success}
	TeamLead      = Event{"fleet.team.lead", "changed who leads a team", false, Success}
	TeamRenamed   = Event{"fleet.team.renamed", "renamed a team", false, Success}
	TeamDeleted   = Event{"fleet.team.deleted", "deleted a team", false, Success}

	MachineTeamChanged = Event{"fleet.machine.team", "changed which team the machine counts toward", false, Success}

	InstitutionCreated   = Event{"fleet.institution.created", "created an institution", false, Success}
	InstitutionAdmins    = Event{"fleet.institution.admins", "changed the admins of an institution", false, Success}
	InstitutionAsked     = Event{"fleet.institution.asked", "asked for a team to join an institution", false, Success}
	InstitutionJoined    = Event{"fleet.institution.joined", "took a team into an institution", false, Success}
	InstitutionDeclined  = Event{"fleet.institution.declined", "turned down a team for an institution", false, Success}
	InstitutionLeft      = Event{"fleet.institution.left", "took a team out of an institution", false, Success}
	InstitutionWithdrawn = Event{"fleet.institution.withdrawn", "withdrew a team's request to join an institution", false, Success}
	InstitutionRenamed   = Event{"fleet.institution.renamed", "renamed an institution", false, Success}
	InstitutionDeleted   = Event{"fleet.institution.deleted", "deleted an institution", false, Success}

	BoardNamed  = Event{"fleet.leaderboard.named", "changed how they appear on the leaderboard", false, Success}
	BoardHidden = Event{"fleet.leaderboard.hidden", "took a person off the leaderboard", false, Success}
	BoardShown  = Event{"fleet.leaderboard.shown", "put a person back on the leaderboard", false, Success}
)

// Events are all of them, in the order in which people see them.
var Events = []Event{
	MachineRequested, MachineAuthorized, MachineRefused, MachineRegistered, MachineApproved, MachineDenied, MachineLapsed, MachineRevoked,
	MachineUnenrolled, MachineSponsorAsked,
	MachineRenamed, MachineSuspended, MachineResumed, MachineAutoUpdateOn, MachineAutoUpdateOff, MachineUpdateNow, MachineProfile, MachineValues, SettingTested,
	ApprovalCreated, ApprovalWithdrawn, ApprovalKeyWithdrawn, EnrollGranted, EnrollGrantChanged, EnrollGrantWithdrawn,
	EnrollmentStarted, EnrollmentAwaiting, EnrollmentFinished, EnrollmentLapsed, SignedIn, SignedOut, SignInRefused,
	ToolApproved, ToolRefused, ToolToken, AppApproved, AppRefused, AppToken, AppRevoked, AccessRefused, AssertionRefused, RefusalsOmitted,
	TokenMinted, UpdateFound, UpdateOffered, UpdateStopped, UpdateResumed, CommitAccepted, CommitRefused,
	NotificationTested, NotificationTestFailed, JournalCut, TrailBroken, TrailTrimmed,
	TeamCreated, TeamShown, TeamHidden, TeamAsked, TeamWithdrawn, TeamJoined, TeamDeclined, TeamLeft, TeamRemoved, TeamLead, TeamRenamed, TeamDeleted,
	MachineTeamChanged,
	InstitutionCreated, InstitutionAdmins, InstitutionAsked, InstitutionJoined, InstitutionDeclined, InstitutionLeft, InstitutionWithdrawn,
	InstitutionRenamed, InstitutionDeleted, AppointmentMade, AppointmentEnded,
	BoardNamed, BoardHidden, BoardShown,
}

// Fields are an entry's details, for programs.
type Fields map[string]any

// AuditEntry is one line of the audit log: the service's own, or a record
// that a machine sent.
type AuditEntry struct {
	ID      int64
	At      time.Time
	Actor   Actor
	Event   string
	Action  string // what the event is to people; empty for a machine's
	Outcome string
	HostID  string
	Detail  string
	Fields  json.RawMessage // a JSON object, or nil

	// The rest is for a machine's record. Everything in one is the machine's
	// word, except At, which is not later than the moment it arrived.
	FromMachine bool
	Target      string
	Stream      string
	Seq         int64
	Claimed     time.Time // the machine's time, as it gave it
	Received    time.Time
	Problem     string // why the trail is not whole here, as the service found it
	Raw         string // the record, byte for byte
}

func (s *Store) audit(ctx context.Context, t *sql.Tx, a Actor, e Event, hostID, detail string, f Fields) error {
	return s.auditAt(ctx, t, s.now(), a, e, hostID, detail, f)
}

func (s *Store) auditAt(ctx context.Context, t *sql.Tx, at time.Time, a Actor, e Event, hostID, detail string, f Fields) error {
	fields := ""
	if len(f) > 0 {
		fields = toJSON(f)
	}
	_, err := t.ExecContext(ctx, `INSERT INTO audit (at, actor, actor_name, peer, event, action, outcome, routine, host_id, detail, fields)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, millis(at), a.Principal, a.Name, a.Peer, e.Name, e.Text, e.Outcome, e.Routine, hostID, detail, fields)
	return err
}

// Audit adds an entry for something that changes nothing else here.
func (s *Store) Audit(ctx context.Context, a Actor, e Event, hostID, detail string, f Fields) error {
	return s.tx(ctx, func(t *sql.Tx) error { return s.audit(ctx, t, a, e, hostID, detail, f) })
}

// AuditFilter chooses entries. An empty field admits every entry.
type AuditFilter struct {
	Source string   // "service" or "machine"
	HostID string   // one machine's
	Host   string   // a machine's identifier, or part of its name
	Actor  string   // part of the name or identifier
	Events []string // any of these names
	Text   string   // words that must all occur somewhere
	From   time.Time
	To     time.Time
	Failed bool // only what did not succeed, or where a trail is not whole

	Sort      string // "at", "actor", "event" or "host"; "at" if empty
	Ascending bool
	Limit     int
	Offset    int
	// After, if it is set, admits only what comes after that entry in the
	// order of "at", newest first.
	After *AuditEntry
}

// auditSources are the two tables with the same columns, in the order of
// auditColumns.
var auditSources = []struct{ name, columns, table, text string }{
	{"service", `0 AS source, id, at, actor, actor_name, peer, event, action, outcome, host_id AS host, detail, fields,
		CASE actor_name WHEN '' THEN actor ELSE actor_name END AS who, '' AS target, '' AS stream, 0 AS seq, 0 AS claimed, 0 AS received, '' AS problem, '' AS raw`, "audit",
		"event || ' ' || action || ' ' || actor || ' ' || actor_name || ' ' || host_id || ' ' || detail || ' ' || peer"},
	{"machine", `1 AS source, id, at, actor, '' AS actor_name, peer, event, '' AS action, outcome, host_id AS host, detail, '' AS fields,
		actor AS who, target, stream, seq, claimed_at AS claimed, received_at AS received, problem, raw`, "trail",
		"event || ' ' || actor || ' ' || host_id || ' ' || target || ' ' || detail || ' ' || peer || ' ' || problem"},
}

func like(s string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

// where is the condition of a filter on one of the sources.
func (f *AuditFilter) where(source int) (string, []any) {
	src := auditSources[source]
	conds, args := []string{"1 = 1"}, []any{}
	add := func(cond string, a ...any) { conds, args = append(conds, cond), append(args, a...) }
	if f.HostID != "" {
		add("host_id = ?", f.HostID)
	}
	if f.Host != "" {
		add(`host_id IN (SELECT id FROM hosts WHERE id = ? OR label LIKE ? ESCAPE '\')`, f.Host, like(f.Host))
	}
	if f.Actor != "" {
		if source == 0 {
			add(`(actor LIKE ? ESCAPE '\' OR actor_name LIKE ? ESCAPE '\')`, like(f.Actor), like(f.Actor))
		} else {
			add(`actor LIKE ? ESCAPE '\'`, like(f.Actor))
		}
	}
	if len(f.Events) > 0 {
		a := make([]any, len(f.Events))
		for i, e := range f.Events {
			a[i] = e
		}
		add("event IN (?"+strings.Repeat(",?", len(a)-1)+")", a...)
	}
	for _, word := range strings.Fields(f.Text) {
		add("("+src.text+`) LIKE ? ESCAPE '\'`, like(word))
	}
	if !f.From.IsZero() {
		add("at >= ?", millis(f.From))
	}
	if !f.To.IsZero() {
		add("at < ?", millis(f.To))
	}
	if f.Failed {
		if source == 0 {
			add("outcome != 'success'")
		} else {
			add("(outcome NOT IN ('success', '') OR problem != '')")
		}
	}
	if a := f.After; a != nil {
		from := 0
		if a.FromMachine {
			from = 1
		}
		switch {
		case source == from:
			add("(at < ? OR (at = ? AND id < ?))", millis(a.At), millis(a.At), a.ID)
		case source < from:
			add("at <= ?", millis(a.At))
		default:
			add("at < ?", millis(a.At))
		}
	}
	return strings.Join(conds, " AND "), args
}

func (f *AuditFilter) sources(each func(source int)) {
	for i, src := range auditSources {
		if f.Source == "" || f.Source == src.name {
			each(i)
		}
	}
}

// AuditLog returns the entries that a filter admits.
func (s *Store) AuditLog(ctx context.Context, f AuditFilter) ([]AuditEntry, error) {
	var parts []string
	var args []any
	f.sources(func(i int) {
		cond, a := f.where(i)
		parts = append(parts, "SELECT "+auditSources[i].columns+" FROM "+auditSources[i].table+" WHERE "+cond)
		args = append(args, a...)
	})
	if len(parts) == 0 {
		return nil, nil
	}
	way := " DESC"
	if f.Ascending {
		way = " ASC"
	}
	order := "at" + way
	if by := map[string]string{"actor": "who", "event": "event", "host": "host"}[f.Sort]; by != "" {
		order = by + " COLLATE NOCASE" + way + ", at DESC"
	}
	// The names of columns come from this file and everything else is bound.
	query := strings.Join(parts, " UNION ALL ") + " ORDER BY " + order + ", source" + way + ", id" + way + " LIMIT ? OFFSET ?" //nolint:gosec // see above
	rows, err := s.read.QueryContext(ctx, query, append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at, claimed, received int64
		var fields, who string
		if err := rows.Scan(&e.FromMachine, &e.ID, &at, &e.Actor.Principal, &e.Actor.Name, &e.Actor.Peer, &e.Event, &e.Action, &e.Outcome,
			&e.HostID, &e.Detail, &fields, &who, &e.Target, &e.Stream, &e.Seq, &claimed, &received, &e.Problem, &e.Raw); err != nil {
			return nil, err
		}
		e.At, e.Claimed, e.Received = fromMillis(at), fromMillis(claimed), fromMillis(received)
		if fields != "" {
			e.Fields = json.RawMessage(fields)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MaxAuditCount is where CountAudit stops.
const MaxAuditCount = 100_000

// CountAudit counts the entries that a filter admits, up to MaxAuditCount.
func (s *Store) CountAudit(ctx context.Context, f AuditFilter) (int, error) {
	total := 0
	var first error
	f.sources(func(i int) {
		cond, args := f.where(i)
		var n int
		err := s.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+auditSources[i].table+" WHERE "+cond+" LIMIT ?)", //nolint:gosec // as in AuditLog
			append(args, MaxAuditCount)...).Scan(&n)
		total += n
		if first == nil {
			first = err
		}
	})
	return min(total, MaxAuditCount), first
}

// MachineEvents returns the names of events in machines' records, up to a
// limit, and only one machine's unless hostID is empty.
func (s *Store) MachineEvents(ctx context.Context, hostID string, limit int) ([]string, error) {
	// Each step finds the next name in an index, so that the number of
	// records does not matter.
	cond := "?1 = ''"
	if hostID != "" {
		cond = "host_id = ?1"
	}
	rows, err := s.read.QueryContext(ctx, `WITH RECURSIVE n(event) AS (
			SELECT MIN(event) FROM trail WHERE `+cond+`
			UNION ALL
			SELECT (SELECT MIN(event) FROM trail WHERE event > n.event AND `+cond+`) FROM n WHERE n.event IS NOT NULL
		) SELECT event FROM n WHERE event IS NOT NULL LIMIT ?2`, hostID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if n != "" {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// LastAudit returns the detail of the newest entry for an event, or "".
func (s *Store) LastAudit(ctx context.Context, e Event) (string, error) {
	var detail string
	err := s.db.QueryRowContext(ctx, `SELECT detail FROM audit WHERE event = ? ORDER BY id DESC LIMIT 1`, e.Name).Scan(&detail)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return detail, err
}

// LastAuditAt is when the last entry of an event about a host was made, or
// zero if there is none.
func (s *Store) LastAuditAt(ctx context.Context, e Event, hostID string) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT at FROM audit WHERE host_id = ? AND event = ? ORDER BY id DESC LIMIT 1`, hostID, e.Name).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromMillis(at), nil
}

// Journaled is how far the service's entries have been copied to its
// journal.
type Journaled struct {
	Entry  int64  // the last one that is there
	Stream string // the journal's, when that was noted
	Seq    int64  // the journal's last record then
}

// Journaled reads the mark.
func (s *Store) Journaled(ctx context.Context) (Journaled, error) {
	var m Journaled
	err := s.db.QueryRowContext(ctx, `SELECT entry, stream, seq FROM journaled WHERE id = 1`).Scan(&m.Entry, &m.Stream, &m.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return m, err
}

// SetJournaled moves the mark.
func (s *Store) SetJournaled(ctx context.Context, m Journaled) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO journaled (id, entry, stream, seq) VALUES (1,?,?,?)
		ON CONFLICT (id) DO UPDATE SET entry = excluded.entry, stream = excluded.stream, seq = excluded.seq`, m.Entry, m.Stream, m.Seq)
	return err
}

// Unjournaled returns the service's entries after one, oldest first.
func (s *Store) Unjournaled(ctx context.Context, after int64, limit int) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, at, actor, actor_name, peer, event, action, outcome, host_id, detail, fields
		FROM audit WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		var fields string
		if err := rows.Scan(&e.ID, &at, &e.Actor.Principal, &e.Actor.Name, &e.Actor.Peer, &e.Event, &e.Action, &e.Outcome, &e.HostID,
			&e.Detail, &fields); err != nil {
			return nil, err
		}
		e.At = fromMillis(at)
		if fields != "" {
			e.Fields = json.RawMessage(fields)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountUnjournaled counts the entries after one.
func (s *Store) CountUnjournaled(ctx context.Context, after int64) (n int, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE id > ?`, after).Scan(&n)
	return n, err
}
