package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/version"
)

// The events in the audit trail. The journal puts "app." before them. People
// search for these names, so they do not change.
const (
	auditKeyCreated        = "zygote.key.created"
	auditEnrolled          = "zygote.host.enrolled"
	auditAwaiting          = "zygote.host.awaiting"
	auditNotApproved       = "zygote.host.not_approved"
	auditRevoked           = "zygote.host.revoked"
	auditAgentStarted      = "zygote.agent.started"
	auditAgentStopped      = "zygote.agent.stopped"
	auditConfigChanged     = "zygote.config.changed"
	auditConfigRefused     = "zygote.config.refused"
	auditPaused            = "zygote.owner.paused"
	auditResumed           = "zygote.owner.resumed"
	auditInstructions      = "zygote.instructions.received"
	auditReleaseKey        = "zygote.release.key"
	auditReleaseAccepted   = "zygote.release.accepted"
	auditReleaseRefused    = "zygote.release.refused"
	auditReleaseSwitched   = "zygote.release.switched"
	auditReleaseProven     = "zygote.release.proven"
	auditReleaseBack       = "zygote.release.rolled_back"
	auditUpdateInstalled   = "zygote.update.installed"
	auditUpdateProven      = "zygote.update.proven"
	auditUpdateRefused     = "zygote.update.refused"
	auditUpdateBack        = "zygote.update.rolled_back"
	auditComponentStarted  = "zygote.component.started"
	auditComponentDraining = "zygote.component.draining"
	auditComponentStopped  = "zygote.component.stopped"
	auditComponentFailed   = "zygote.component.failed"
	auditComponentAltered  = "zygote.component.altered"
	auditComponentRemoved  = "zygote.component.removed"
	auditJobsRemoved       = "zygote.jobs.removed"
	auditJobsStopped       = "zygote.jobs.stopped"
	auditJobsHeld          = "zygote.jobs.held"
	auditJobsResumed       = "zygote.jobs.resumed"
	auditJobsRefused       = "zygote.jobs.refused"   // a request for a job's container
	auditTokenObtained     = "zygote.token.obtained" //nolint:gosec // the name of an event
	auditUnreachable       = "zygote.service.unreachable"
	auditReachable         = "zygote.service.reachable"
	auditAuditLost         = "zygote.audit.lost"
	auditLogsLost          = "zygote.logs.lost"
	auditActivityLost      = "zygote.activity.lost"
)

const (
	// unreachableAfter is how long the service must be silent to be worth a
	// record.
	unreachableAfter = 15 * time.Minute
	maxAuditText     = 2 << 10
)

// The journal is at most about this many files of this size, and much smaller in
// fact, since all but the newest are compressed. Tests change the size.
const auditFiles = 8

var auditFileSize int64 = 4 << 20

// auditFlush is how long an event may wait to be written. Tests let it wait,
// since each write goes to the disk for sure.
var auditFlush time.Duration

// trail is the audit trail: what this program did to the machine, and on whose
// word. It cannot be turned off.
type trail struct {
	journal *audit.Journal
	secrets *secrets
	log     *slog.Logger

	mu    sync.Mutex
	path  string
	noted map[string]string // what was last recorded about things that last
}

func auditDir(cfg *Config) string { return filepath.Join(cfg.stateDir, "audit") }

// openTrail opens the journal. Only one process may have it open, which the
// lock on the state directory ensures.
func openTrail(cfg *Config, hidden *secrets, log *slog.Logger) (*trail, error) {
	dir := auditDir(cfg)
	if err := makeDir(dir, 0o700); err != nil {
		return nil, err
	}
	t := &trail{path: filepath.Join(dir, "noted.json"), secrets: hidden, log: log, noted: map[string]string{}}
	if err := readJSON(t.path, &t.noted); err != nil {
		// It only keeps events from being recorded twice.
		log.Warn("starting the notes for the audit trail anew", "error", err)
		t.noted = map[string]string{}
	}
	var err error
	t.journal, err = audit.Open(audit.Options{
		Path: filepath.Join(dir, "journal"), MaxSize: auditFileSize, MaxNum: auditFiles,
		FlushInterval: auditFlush, Subsys: "ZYGOTE", Logger: log,
	})
	return t, err
}

func (t *trail) close() {
	if err := t.journal.Close(); err != nil {
		t.log.Error("could not finish the audit trail", "error", err)
	}
}

// record adds an event. It does not wait for the disk.
func (t *trail) record(name string, ev audit.AppEvent) {
	clean := func(s string) string { return cut(t.secrets.hide(s), maxAuditText) }
	ev.Type, ev.Reason, ev.Error, ev.Subject = name, clean(ev.Reason), clean(ev.Error), clean(ev.Subject)
	ev.Outcome = cmp.Or(ev.Outcome, "success")
	if ev.Error != "" {
		ev.Outcome = "failure"
	}
	for k, v := range ev.Details {
		if s, ok := v.(string); ok {
			ev.Details[k] = clean(s)
		}
	}
	t.journal.RecordApp(context.Background(), ev)
}

// news reports whether value differs from what was last noted under key, and
// notes it. That outlasts a restart.
func (t *trail) news(key, value string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.noted[key] == value {
		return false
	}
	if value == "" {
		delete(t.noted, key)
	} else {
		t.noted[key] = value
	}
	if err := writeJSON(t.path, t.noted); err != nil {
		t.log.Error("could not save the notes for the audit trail", "error", err)
	}
	return true
}

// settings records which settings differ from those of the last start. What
// they are is not for the service to know.
func (t *trail) settings(cfg *Config) {
	t.mu.Lock()
	var before map[string]string
	_ = json.Unmarshal([]byte(t.noted["config"]), &before)
	t.mu.Unlock()
	now := cfg.digests()
	text, _ := json.Marshal(now)
	first := before == nil
	if !t.news("config", string(text)) {
		return
	}
	t.news("config refused", "")
	details := map[string]any{"Names": changedNames(before, now), "Digest": hash(now)}
	if first {
		details["First"] = true
	} else if !slices.ContainsFunc(slices.Collect(maps.Keys(before)), func(name string) bool { return slices.Contains(Knobs, name) }) {
		details["Renamed"] = true // noted by a version that named settings as in config.json
	}
	t.record(auditConfigChanged, audit.AppEvent{Subject: "config", Details: details})
}

// digests returns a hash of each setting, by the name of its knob.
func (c *Config) digests() map[string]string {
	out := map[string]string{}
	add := func(name string, v any) { out[name] = hash(v)[:16] }
	add(knobURL, c.Service)
	add(knobReleaseKeys, c.ReleaseKeys)
	if c.caFile != "" { // a machine without one notes no change
		add(knobCAFile, []string{c.caFile, string(c.caPEM)})
	}
	if c.Allow != nil {
		for _, kv := range policyConf(c.Allow) {
			add(kv[0], kv[1])
		}
	}
	add(knobSelfUpdate, c.SelfUpdate)
	add(knobSendLogs, c.SendLogs)
	add(knobLogBuffer, c.LogBufferMB)
	return out
}

func changedNames[V any](before, now map[string]V) []string {
	var names []string
	for name, v := range now {
		if old, ok := before[name]; !ok || !reflect.DeepEqual(old, v) {
			names = append(names, name)
		}
	}
	for name := range before {
		if _, ok := now[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// hostKey records a key that was not there before, whoever made it.
func (t *trail) hostKey(thumbprint string) {
	if t.news("key", thumbprint) {
		t.record(auditKeyCreated, audit.AppEvent{Subject: thumbprint})
	}
}

func (t *trail) instructions(before, now *api.Desired) {
	if before == nil {
		before = &api.Desired{}
	}
	details := map[string]any{"Generation": now.Generation, "Suspended": now.Suspended}
	if now.Release != nil {
		details["ReleaseDigest"] = now.Release.Digest()
	}
	if now.Update != nil {
		details["UpdateDigest"] = now.Update.Digest()
	}
	if names := changedNames(before.Values, now.Values); len(names) > 0 {
		details["ChangedValues"] = names
	}
	t.record(auditInstructions, audit.AppEvent{Subject: now.Generation, Details: details})
}

// endorsement records an endorsement of a release key that the machine took.
func (t *trail) endorsement(d *release.Endorsed) {
	details := map[string]any{"Key": d.KeyID, "EndorsedBy": d.By, "Issued": d.Issued.UTC().Format(time.RFC3339), "Signs": d.Scope()}
	if d.Revoked {
		details["Revoked"] = true
	}
	t.record(auditReleaseKey, audit.AppEvent{Subject: d.KeyID, Reason: "endorsement taken", Details: details})
}

// verdict records what became of a release that the service asked for.
func (t *trail) verdict(d *api.Desired, p *plan, err error) {
	digest := d.Release.Digest()
	details := map[string]any{"Generation": d.Generation, "ReleaseDigest": digest}
	if err != nil {
		if t.news("release", "refused "+hash([]string{planKey(d), err.Error()})) {
			t.record(auditReleaseRefused, audit.AppEvent{Subject: digest, Error: err.Error(), Details: details})
		}
		return
	}
	if t.news("release", "accepted "+hash(planKey(d))) {
		maps.Copy(details, p.details())
		t.record(auditReleaseAccepted, audit.AppEvent{Subject: digest, Details: details})
	}
}

func (p *plan) details() map[string]any {
	return map[string]any{"ReleaseDigest": p.digest, "Name": p.rel.Name, "Version": p.rel.Version, "Epoch": p.rel.Epoch}
}

// updateRefused records why an update is not installed, once for each reason.
func (t *trail) updateRefused(digest, reason string) {
	if t.news("update refused", hash([]string{digest, reason})) {
		t.record(auditUpdateRefused, audit.AppEvent{Subject: digest, Error: reason})
	}
}

func (t *trail) component(name string, b *box, reason string) {
	t.record(name, audit.AppEvent{Subject: b.name, Reason: reason, Details: map[string]any{"Container": b.ID, "Image": b.Image}})
}

// draining records that a component was told to take no more work, and how
// long it may take to finish what it has.
func (t *trail) draining(b *box, reason string, left time.Duration) {
	t.record(auditComponentDraining, audit.AppEvent{Subject: b.name, Reason: reason, Details: map[string]any{
		"Container": b.ID, "Image": b.Image, "LimitSeconds": int64(max(left, 0) / time.Second)}})
}

// service records that the service has been silent for long, and that it is
// back.
func (t *trail) service(away time.Duration, err error) {
	details := map[string]any{"AwaySeconds": int64(away / time.Second)}
	switch {
	case err == nil && t.news("service", ""):
		t.record(auditReachable, audit.AppEvent{Subject: "service", Details: details})
	case err != nil && away >= unreachableAfter && t.news("service", "unreachable"):
		t.record(auditUnreachable, audit.AppEvent{Subject: "service", Error: err.Error(), Details: details})
	}
}

func (t *trail) token(p *api.PoolToken) {
	t.record(auditTokenObtained, audit.AppEvent{Subject: tokenID(p.Token), Details: map[string]any{"Expires": p.Expires.Unix()}})
}

// tokenID returns the name of a token, which says nothing about its contents:
// the one it carries, or else the start of its hash.
func tokenID(token string) string {
	if parts := strings.Split(token, "."); len(parts) == 3 {
		var claims struct {
			ID string `json:"jti"`
		}
		data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
		if err == nil && json.Unmarshal(data, &claims) == nil && claims.ID != "" {
			return cut(claims.ID, 100)
		}
	}
	sum := sha256.Sum256([]byte(token))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func (t *trail) started(sum string) {
	details := map[string]any{"Version": version.Version, "Commit": version.Commit}
	if sum != "" {
		details["SHA256"] = sum
	}
	t.record(auditAgentStarted, audit.AppEvent{Subject: "agent", Details: details})
}

// owner records the owner's switch. Who it was is what the command found out
// about the person who ran it.
func (t *trail) owner(paused bool, who string) {
	name := auditResumed
	if paused {
		name = auditPaused
	}
	t.record(name, audit.AppEvent{Subject: "host", Actor: cut(t.secrets.hide(who), 100)})
}

// altered returns what somebody other than this program did to a container of
// ours, or nothing if it is of no interest or was us.
func (e *engine) altered(ev docker.Event, b *box) string {
	command, exec := strings.CutPrefix(ev.Action, "exec_create: ")
	switch {
	case exec:
		ours := [][]string{b.meta.Drain, b.meta.Idle, b.meta.Report}
		if e.goal.plan != nil && e.goal.plan.parts[b.name] != nil {
			ours = append(ours, e.goal.plan.parts[b.name].c.Reload)
		}
		if slices.ContainsFunc(ours, func(cmd []string) bool { return strings.Join(cmd, " ") == command }) {
			return ""
		}
		// The arguments may hold anything.
		program, _, _ := strings.Cut(command, " ")
		return "a command was run in it: " + program
	case ev.Action == "kill":
		if _, ok := e.leaving[b.ID]; ok {
			return ""
		}
		return "it was stopped or sent a signal"
	}
	return map[string]string{
		"rename": "it was renamed", "update": "its limits were changed", "pause": "it was frozen",
		"unpause": "it was thawed", "extract-to-dir": "files were copied into it",
	}[ev.Action]
}

// RefuseConfig stops everything because the settings cannot be used.
func RefuseConfig(ctx context.Context, cfg *Config, d dockerAPI, why error) error {
	if err := makeDir(cfg.stateDir, 0o700); err != nil {
		return err
	}
	unlock, err := lock(cfg.stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	t, err := openTrail(cfg, &secrets{}, slog.Default())
	if err == nil {
		// systemd tries again every few seconds.
		if t.news("config refused", why.Error()) {
			t.record(auditConfigRefused, audit.AppEvent{Subject: "config", Error: why.Error()})
		}
		t.close()
	}
	if stop := StopAll(ctx, cfg, d, false); stop != nil {
		return errors.Join(err, stop)
	}
	// Nothing is left that would go on without an agent, so this end is none
	// to count.
	return errors.Join(err, changeRuns(cfg, func(r *runs) { r.Running, r.Counted = nil, os.Getenv("INVOCATION_ID") }))
}
