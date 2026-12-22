package server

import (
	"cmp"
	"context"
	"crypto/mldsa"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/policy"
	"github.com/bbockelm/htc-fleet/release"
)

// webSetting is one variable of a host's release.
type webSetting struct {
	Name        string   `json:"name"`
	Type        string   `json:"type,omitempty"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Min         *int64   `json:"min,omitempty"`
	Max         *int64   `json:"max,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
	// Kind says what the value means beyond its type: kindDuration and the
	// others. Empty if nothing more is known.
	Kind string `json:"kind,omitempty"`
	// Inherited is the value without the host's own: the profile's, or the
	// release's default. It is nil if neither has one.
	Inherited *string `json:"inherited"`
	From      string  `json:"from"` // "profile", "release" or ""
	// Own is the host's own value, if it has one.
	Own      *string    `json:"own"`
	SetBy    string     `json:"set_by,omitempty"`
	SetByWho *webPerson `json:"set_by_person,omitempty"`
	SetAt    *time.Time `json:"set_at,omitempty"`
	Editable bool       `json:"editable"`
	// Removable says that the host's own value may be removed: by staff, or
	// by the owner, who may always take back a value they set.
	Removable bool `json:"removable"`
	// OwnerMaySet says that the profile leaves this to the owner.
	OwnerMaySet bool `json:"owner_may_set"`
	// Problem is why the present value cannot be used.
	Problem string `json:"problem,omitempty"`
	// Unused is set for an own value that has no effect.
	Unused string `json:"unused,omitempty"`
	// Limit is what the profile allows an owner to choose, for a setting
	// whose values give the fleet more or less.
	Limit *webLimit `json:"limit,omitempty"`
	// Effective is the value in effect, if the host's own gives more than
	// Limit allows.
	Effective *string `json:"effective,omitempty"`
}

// webLimit is the value that an owner's may give no more than.
type webLimit struct {
	// Way is how values compare: "at_least" (a higher value gives less),
	// "at_most", "subset" (networks within the limit's), "superset" (the
	// limit's networks and more), "order", "adds" ($(NAME) && (conditions))
	// or "exact" (the limit's value only).
	Way   string `json:"way"`
	Value string `json:"value"`
	// Order, for "order", are the values from the one that gives least.
	Order []string `json:"order,omitempty"`
	// Binds says that the limit holds for the values that the person sets:
	// it does not for staff.
	Binds bool `json:"binds"`
}

func settings(a *assignment, own map[string]store.Value, who people, q *request) []webSetting {
	staff := q.staff
	out := []webSetting{}
	problems := map[string]string{}
	for _, p := range a.Problems {
		problems[p.Variable] = p.Reason
	}
	withOwn := func(v webSetting) webSetting {
		if o, ok := own[v.Name]; ok {
			v.Own, v.SetBy, v.SetAt = &o.Value, o.SetBy, timeOrNil(o.SetAt)
			v.Removable = v.Editable || !o.ByStaff
			if o.SetByPrincipal != "" {
				p := who.show(q, o.SetByPrincipal, o.SetBy)
				v.SetByWho = &p
			}
		}
		return v
	}
	declared, format := map[string]release.Variable{}, 0
	if a.Release != nil {
		declared, format = a.Release.Variables, a.Release.Format
	}
	for _, name := range sortedKeys(declared) {
		d := declared[name]
		v := webSetting{Name: name, Type: d.Type, Description: d.Description, Enum: d.Enum, Min: d.Min, Max: d.Max,
			Pattern: d.Pattern, Kind: knobKind(format, name, d), Problem: problems[name], OwnerMaySet: slices.Contains(a.Profile.OwnerMaySet, name)}
		if p, ok := a.Profile.Values[name]; ok {
			v.Inherited, v.From = &p, "profile"
		} else if d.Default != nil {
			v.Inherited, v.From = d.Default, "release"
		}
		l, hasLimit := a.limitOf(name)
		unset := hasLimit && l.unset
		v.Editable = staff || v.OwnerMaySet && !unset
		switch {
		case slices.Contains(a.Unused, name) && unset:
			v.Unused = "Only staff can set this: the profile has no value for it."
		case slices.Contains(a.Unused, name):
			v.Unused = "The profile no longer lets the owner set this."
		}
		if hasLimit && !unset {
			v.Limit = &webLimit{Way: string(l.way), Value: l.value, Order: l.order, Binds: !staff}
		}
		if i := slices.IndexFunc(a.Limited, func(l limited) bool { return l.Name == name }); i >= 0 {
			v.Effective = &a.Limited[i].Effective
		}
		out = append(out, withOwn(v))
	}
	for _, name := range sortedKeys(own) {
		if _, ok := declared[name]; !ok {
			out = append(out, withOwn(webSetting{Name: name, Problem: problems[name], Editable: staff || !own[name].ByStaff,
				Unused: "The release has no such setting."}))
		}
	}
	return out
}

type webRendered struct {
	Name     string            `json:"name"`
	Image    string            `json:"image"`
	Program  string            `json:"program,omitempty"` // of a process
	Command  []string          `json:"command"`
	Network  string            `json:"network"`
	Env      map[string]string `json:"env"`
	Mounts   []string          `json:"mounts"`
	Powers   []string          `json:"powers"` // what it may do beyond an ordinary container
	Files    []webFile         `json:"files"`
	TokenDir string            `json:"token_file,omitempty"`
}

type webFile struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

// rendered is the release as the host will run it.
func rendered(a *assignment) ([]webRendered, *webIsolation, error) {
	if a == nil || a.Release == nil || !a.ok() {
		return nil, nil, nil
	}
	r, err := a.render()
	if err != nil {
		return nil, nil, err
	}
	out := []webRendered{}
	for _, c := range r.Components {
		v := webRendered{Name: c.Name, Image: c.Image, Program: c.Program, Command: c.Command, Network: c.Network, Env: c.Env,
			Mounts: []string{}, Powers: powers(&c), Files: []webFile{}, TokenDir: c.TokenFile}
		for _, m := range c.Mounts {
			text := m.Source + " at " + m.Target
			if m.ReadOnly {
				text += ", read-only"
			}
			v.Mounts = append(v.Mounts, text)
		}
		for _, f := range c.Files {
			v.Files = append(v.Files, webFile{c.ConfigDir + "/" + f.Path, f.Template})
		}
		out = append(out, v)
	}
	return out, isolation(r), nil
}

// webIsolation lists the release's isolated networks, each with what its
// containers may reach, and what is blocked beyond what always is.
type webIsolation struct {
	Zones  []webZone `json:"zones"`
	Blocks []string  `json:"blocks"`
}

type webZone struct {
	Name    string   `json:"name"`
	Network string   `json:"network"`
	Bridge  string   `json:"bridge"`
	Reaches []string `json:"reaches"`
}

func isolation(r *release.Release) *webIsolation {
	if r.Isolation == nil {
		return nil
	}
	// Render has checked them.
	nets := func(text string) []string {
		list, _ := release.ParseNets(text)
		out := make([]string, 0, len(list))
		for _, n := range list {
			out = append(out, n.String())
		}
		return out
	}
	on := func(ports []string) string {
		if len(ports) == 0 {
			return ""
		}
		return " on " + strings.Join(ports, ", ")
	}
	out := &webIsolation{Zones: []webZone{}, Blocks: []string{}}
	for i := range r.Isolation.Zones {
		z := &r.Isolation.Zones[i]
		v := webZone{Name: z.Name, Network: z.Network, Bridge: r.Bridge(z), Reaches: []string{}}
		for _, x := range z.Reach {
			switch {
			case x.Resolvers:
				v.Reaches = append(v.Reaches, "the machine's DNS resolvers")
			case x.Pool:
				v.Reaches = append(v.Reaches, "the pool, "+x.Host+on(x.Ports)+", on the machine's own networks too")
			case x.Host != "":
				v.Reaches = append(v.Reaches, x.Host+on(x.Ports))
			default:
				for _, n := range nets(x.Nets) {
					v.Reaches = append(v.Reaches, n+on(x.Ports))
				}
			}
		}
		out.Zones = append(out.Zones, v)
	}
	if b := r.Isolation.Block; b != nil {
		out.Blocks = append(out.Blocks, nets(b.Nets)...)
		for _, p := range b.Ports {
			out.Blocks = append(out.Blocks, "port "+p+" anywhere")
		}
	}
	return out
}

func powers(c *release.Component) []string {
	out := []string{}
	add := func(on bool, text string) {
		if on {
			out = append(out, text)
		}
	}
	add(c.DockerSocket, "controls Docker (root access to the machine)")
	add(c.DockerJobs != nil, "starts containers for its jobs, with only what jobs need")
	add(c.HostPID, "sees every process on the machine")
	add(c.Network == "host", "shares the machine's network")
	add(c.GPUs, "uses the GPUs")
	add(c.WritableCgroup, "manages control groups")
	for _, v := range c.CapAdd {
		out = append(out, "has the capability "+v)
	}
	for _, v := range c.Devices {
		out = append(out, "uses the device "+v)
	}
	return out
}

type webPoolToken struct {
	ID       string    `json:"id"`
	Subject  string    `json:"subject"`
	IssuedAt time.Time `json:"issued_at"`
	Expires  time.Time `json:"expires"`
}

type webEvent struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

type webMachineInfo struct {
	webHost
	Principal   string                `json:"principal"` // the owner's
	Key         string                `json:"key"`       // thumbprint
	Fingerprint string                `json:"fingerprint"`
	SourceIP    string                `json:"source_ip"`
	Suspended   bool                  `json:"suspended"`
	RevokedAt   *time.Time            `json:"revoked_at"`
	Machine     api.Machine           `json:"machine"`
	Components  []api.ComponentStatus `json:"components"`
	ReportedAt  *time.Time            `json:"reported_at"`
	ClockOff    int                   `json:"clock_off"` // seconds, if the host's clock is far off
	ProfileText string                `json:"profile_description"`
	Settings    []webSetting          `json:"settings"`
	Rendered    []webRendered         `json:"rendered"`
	Isolation   *webIsolation         `json:"isolation"` // null if the release has none
	PoolTokens  []webPoolToken        `json:"pool_tokens"`
	// SendsLogs is nil until the machine has reported.
	SendsLogs *bool          `json:"sends_logs"`
	Logs      []webLogSource `json:"logs"`
	TrailAt   *time.Time     `json:"trail_at"` // when a record of its audit trail last came
	// DockerProblem, SendProblem, IsolationProblem and InstallProblem are
	// what the machine said about itself in its last report.
	DockerProblem    string `json:"docker_problem"`
	SendProblem      string `json:"send_problem"`
	IsolationProblem string `json:"isolation_problem"`
	InstallProblem   string `json:"install_problem"`
	// Held is the release that the machine's allow settings keep from it,
	// and why: "r 2 because its allow settings in ... refuse it: ...".
	Held string `json:"held,omitempty"`
	// HostSettings is what the machine said about its own settings; nil if it
	// said nothing.
	HostSettings *webHostSettings `json:"host_settings"`
	Events       []webEvent       `json:"events"`
	// Distress are the last reports of a Windows PC about its own part.
	Distress []webDistress `json:"distress"`
	Profiles []string      `json:"profiles,omitempty"` // for staff
	Staff    bool          `json:"staff"`
	// Asked is the team or institution asked to approve a machine that
	// waits; nil for staff.
	Asked *webSponsor `json:"asked"`
	// Sponsors are the teams and institutions that vouched for it, or hold
	// it now.
	Sponsors []webSponsor `json:"sponsors"`
	// SponsorOptions are what its owner may ask while it waits.
	SponsorOptions []webSponsorOption `json:"sponsor_options"`
	// AutoUpdate is set for a machine that installs the packages of updates
	// itself once it is let.
	AutoUpdate *webAutoUpdate `json:"auto_update,omitempty"`
	// MayUpdateNow says that the person may have the update offered to the
	// machine now, out of its turn.
	MayUpdateNow bool `json:"may_update_now"`
}

// webAutoUpdate is whether a machine installs the packages of updates itself.
type webAutoUpdate struct {
	On bool `json:"on"` // as its owner or staff chose here
	// Blocked says that the machine's own settings forbid it, and Local that
	// they turn it on.
	Blocked bool `json:"blocked"`
	Local   bool `json:"local"`
}

const historyLength = 50

func (s *Server) webMachine(w http.ResponseWriter, r *http.Request, q *request) {
	out, err := s.machineInfo(r.Context(), q)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) machineInfo(ctx context.Context, q *request) (*webMachineInfo, error) {
	h := q.host
	names, err := s.store.ReleaseNames(ctx)
	if err != nil {
		return nil, err
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA87(), h.PublicKey)
	if err != nil {
		return nil, err
	}
	principals := []string{h.Owner}
	for _, v := range h.Values {
		principals = append(principals, v.SetByPrincipal)
	}
	who, err := s.people(ctx, principals...)
	if err != nil {
		return nil, err
	}
	out := &webMachineInfo{webHost: s.summary(h, names, who, q), Principal: h.Owner, Key: h.Thumbprint, Fingerprint: release.Fingerprint(pub), SourceIP: h.SourceIP,
		Suspended: h.Suspended, RevokedAt: timeOrNil(h.RevokedAt), Machine: h.Machine, Components: []api.ComponentStatus{},
		Settings: []webSetting{}, Rendered: []webRendered{}, PoolTokens: []webPoolToken{}, Events: []webEvent{}, Distress: []webDistress{}, Staff: q.staff}
	if err := s.machineSponsors(ctx, q, out); err != nil {
		return nil, err
	}
	out.MayUpdateNow = s.mayUpdateNow(q, h)
	if installsPackages(h) && h.State != store.StateRevoked {
		out.AutoUpdate = &webAutoUpdate{On: h.AutoUpdate, Blocked: h.Status != nil && h.Status.SelfUpdate == api.SelfUpdateOff,
			Local: h.Status != nil && h.Status.SelfUpdate == api.SelfUpdatePackageLocal}
	}
	if h.Status != nil {
		out.Components = append(out.Components, h.Status.Components...)
		out.ReportedAt = timeOrNil(h.StatusAt)
		out.DockerProblem, out.SendProblem = h.Status.DockerProblem, h.Status.SendProblem
		out.IsolationProblem = h.Status.IsolationProblem
		out.InstallProblem = s.installProblem(h)
		out.HostSettings = hostSettings(h.Status.Settings)
		if off := h.Status.Time.Sub(h.StatusAt); !h.Status.Time.IsZero() && off.Abs() > 2*time.Minute {
			out.ClockOff = int(off / time.Second)
		}
	}
	if a := s.assignment(h); a != nil && h.State != store.StateRevoked {
		out.Settings = settings(a, h.Values, who, q)
		if a.Profile != nil {
			out.ProfileText = a.Profile.Description
		}
		if a.fits() && !a.ok() {
			out.Held = a.releaseName() + " because " + a.why()
		}
		list, iso, err := rendered(a)
		if err != nil {
			return nil, err
		}
		out.Rendered = append(out.Rendered, list...)
		out.Isolation = iso
	}
	if q.staff {
		if snap := s.snapshot(); snap != nil {
			out.Profiles = profilesFor(snap, h)
		}
	}
	tokens, err := s.store.LivePoolTokens(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	for _, t := range tokens {
		out.PoolTokens = append(out.PoolTokens, webPoolToken{t.JTI, t.Subject, t.IssuedAt, t.Expires})
	}
	if h.Status != nil {
		sends := h.Status.SendsLogs
		out.SendsLogs = &sends
	}
	out.Logs = s.logSources(q, h.ID)
	trails, last, err := s.store.TrailStreams(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	if trails > 0 {
		out.TrailAt = timeOrNil(last)
	}
	reports, err := s.store.Distresses(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range reports {
		out.Distress = append(out.Distress, webDistress{At: d.At, MadeAt: d.Claimed, Problem: d.Problem, Log: d.Log})
	}
	events, err := s.store.Events(ctx, h.ID, historyLength)
	for _, e := range events {
		out.Events = append(out.Events, webEvent{e.At, e.Text})
	}
	return out, err
}

// webHostSettings is what a machine said about its own settings.
type webHostSettings struct {
	Origins    []webOrigin    `json:"origins"`
	Allow      *policy.Policy `json:"allow"` // nil if the machine did not say
	AllowLacks string         `json:"allow_lacks,omitempty"`
	// AllowLeftOut says that the policy was too large to report or keep.
	AllowLeftOut bool `json:"allow_left_out,omitempty"`
}

// webOrigin is where one setting comes from.
type webOrigin struct {
	Name string `json:"name"`
	From string `json:"from"` // as a sentence ends
}

func hostSettings(in *api.Settings) *webHostSettings {
	if in == nil {
		return nil
	}
	out := &webHostSettings{Origins: []webOrigin{}, Allow: in.Allow, AllowLacks: in.AllowLacks, AllowLeftOut: in.AllowLeftOut}
	for _, name := range sortedKeys(in.Origins) {
		out.Origins = append(out.Origins, webOrigin{name, originText(name, in.Origins[name], in.File)})
	}
	return out
}

// originText says where a setting comes from.
func originText(name, from, file string) string {
	switch from {
	case api.FromFile:
		text := "from " + cmp.Or(file, "the settings file")
		if name == "allow" {
			text += " (replaces the built-in policy)"
		}
		return text
	case api.FromInstall:
		return "from htc-zygote install"
	case api.FromDefault:
		return "built-in default"
	}
	if strings.HasPrefix(from, "/") {
		return "from " + from
	}
	return from
}

func webProblems(problems []fleetrepo.Problem) []webProblem {
	out := []webProblem{}
	for _, p := range problems {
		out = append(out, webProblem{p.Variable, p.Reason})
	}
	return out
}

// fresh reads the request's host again, under s.changing.
func (s *Server) fresh(ctx context.Context, q *request) (*store.Host, *fleetrepo.Snapshot, error) {
	snap := s.snapshot()
	if snap == nil {
		return nil, nil, errUnavailable
	}
	h, err := s.store.Host(ctx, q.host.ID)
	if err == nil && h.State == store.StateRevoked {
		err = store.ErrState
	}
	return h, snap, err
}

// webValues sets or removes a host's own values.
func (s *Server) webValues(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Changes map[string]*string `json:"changes"` // null removes
	}
	if !webRead(w, r, &in) {
		return
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	h, snap, err := s.fresh(r.Context(), q)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	before := assign(snap, h.Profile, h.Values, h)
	if before.Profile == nil {
		webError(w, http.StatusConflict, "no_profile", "The machine needs a profile first.")
		return
	}
	own := maps.Clone(h.Values)
	var bad []fleetrepo.Problem
	if bad = knobValues(before.Release, in.Changes); len(bad) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, webFailure{Error: "invalid", Message: "Not saved. Some values do not fit the release.",
			Problems: webProblems(bad)})
		return
	}
	for _, name := range slices.Sorted(maps.Keys(in.Changes)) {
		value := in.Changes[name]
		old, had := own[name]
		mine := had && !old.ByStaff && value == nil // an owner may always take back a value
		l, limited := before.limitOf(name)
		if !q.staff && !mine && (!slices.Contains(before.Profile.OwnerMaySet, name) || limited && l.unset) {
			s.refused(r, q.actor(), store.AccessRefused, h.ID, "staff_only", "Only staff can change "+cleanText(name, maxField)+".")
			webError(w, http.StatusForbidden, "staff_only", "Only staff can change "+cleanText(name, maxField)+".")
			return
		}
		if value == nil {
			delete(own, name)
			continue
		}
		// An owner may only give the same as the profile, or less.
		if limited && !q.staff && !l.within(*value) {
			bad = append(bad, fleetrepo.Problem{Variable: name, Reason: l.refusal(*value)})
		}
		own[name] = store.Value{Value: *value, ByStaff: q.staff}
	}
	if len(in.Changes) == 0 {
		webError(w, http.StatusUnprocessableEntity, "empty", "Nothing was changed.")
		return
	}
	if len(bad) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, webFailure{Error: "invalid", Problems: webProblems(bad),
			Message: "Not saved. You can only choose values that give the same as the profile or less."})
		return
	}
	// The change must not bring a problem of its own. One that was there
	// before may stay, so that several can be put right one at a time.
	after := assign(snap, h.Profile, own, h)
	for _, p := range after.Problems {
		_, touched := in.Changes[p.Variable]
		same := slices.ContainsFunc(before.Problems, func(b fleetrepo.Problem) bool { return b == p })
		if !same || (touched && !p.Missing) {
			bad = append(bad, p)
		}
	}
	if len(bad) == 0 && after.fits() {
		if _, err := after.render(); err != nil {
			bad = append(bad, fleetrepo.Problem{Reason: err.Error()})
		}
	}
	if len(bad) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, webFailure{Error: "invalid", Message: "Not saved. Some values do not fit the release.",
			Problems: webProblems(bad)})
		return
	}
	if err := s.store.SetValues(r.Context(), q.actor(), h.ID, in.Changes, q.staff); err != nil {
		s.webFail(w, r, err)
		return
	}
	s.hub.changed(h.ID)
	writeJSON(w, http.StatusOK, struct{}{})
}

// knobValues takes values for a release whose variables are knobs as
// HTCondor would: a name in any case is the variable's, and a value is
// written as in HTCondor's configuration, so that 2 * $(MINUTE) is 120. It
// changes changes in place.
func knobValues(r *fleetrepo.Release, changes map[string]*string) (bad []fleetrepo.Problem) {
	if r == nil || r.Format != release.FormatConf {
		return nil
	}
	out := map[string]*string{}
	for _, typed := range slices.Sorted(maps.Keys(changes)) {
		value := changes[typed]
		name, v, ok := r.Lookup(typed)
		if !ok {
			name = typed // refused later, unless it is taken back
		} else if value != nil {
			n, err := fleetrepo.NormalizeValue(name, v, *value)
			if err == nil {
				err = fleetrepo.CheckKnob(r.Format, name, v, n)
			}
			if err != nil {
				bad = append(bad, fleetrepo.Problem{Variable: name, Reason: err.Error()})
				continue
			}
			value = &n
		}
		if _, twice := out[name]; twice {
			bad = append(bad, fleetrepo.Problem{Variable: name, Reason: "is given twice, in different cases"})
		}
		out[name] = value
	}
	clear(changes)
	maps.Copy(changes, out)
	return bad
}

// webProfileChange says what another profile would mean for a host.
type webProfileChange struct {
	Profile     string       `json:"profile"`
	Description string       `json:"description"`
	From        string       `json:"from"` // releases
	To          string       `json:"to"`
	Values      []webDiff    `json:"values"`
	Problems    []webProblem `json:"problems"` // that stop the change unless removed
	Waiting     []webProblem `json:"waiting"`  // values that the host will wait for
	Unused      []string     `json:"unused"`
	// Held says why the host's own settings refuse the release, so that it
	// would keep its previous configuration.
	Held string `json:"held,omitempty"`
}

type webDiff struct {
	Name string  `json:"name"`
	From *string `json:"from"`
	To   *string `json:"to"`
}

func (s *Server) profileChange(h *store.Host, snap *fleetrepo.Snapshot, profile string, remove []string) *webProfileChange {
	own := maps.Clone(h.Values)
	for _, n := range remove {
		delete(own, n)
	}
	old, next := assign(snap, h.Profile, h.Values, h), assign(snap, profile, own, h)
	out := &webProfileChange{Profile: profile, From: old.releaseName(), To: next.releaseName(), Values: []webDiff{},
		Problems: []webProblem{}, Waiting: []webProblem{}, Unused: append([]string{}, next.Unused...)}
	if next.Profile != nil {
		out.Description = next.Profile.Description
	}
	if next.fits() {
		out.Held = next.refusal(next.releaseName())
	}
	for _, p := range next.Problems {
		if p.Missing {
			out.Waiting = append(out.Waiting, webProblem{p.Variable, p.Reason})
		} else {
			out.Problems = append(out.Problems, webProblem{p.Variable, p.Reason})
		}
	}
	before, after := old.effective(), next.effective()
	all := maps.Clone(before)
	maps.Copy(all, after)
	for _, n := range sortedKeys(all) {
		f, hadF := before[n]
		t, hadT := after[n]
		if hadF == hadT && f == t {
			continue
		}
		d := webDiff{Name: n}
		if hadF {
			d.From = &f
		}
		if hadT {
			d.To = &t
		}
		out.Values = append(out.Values, d)
	}
	return out
}

// effective are the values with the release's defaults.
func (a *assignment) effective() map[string]string {
	out := map[string]string{}
	if a.Release != nil {
		for n, v := range a.Release.Variables {
			if v.Default != nil {
				out[n] = *v.Default
			}
		}
	}
	maps.Copy(out, a.Values)
	return out
}

func (s *Server) webProfilePreview(w http.ResponseWriter, r *http.Request, q *request) {
	snap := s.snapshot()
	if snap == nil {
		s.webFail(w, r, errUnavailable)
		return
	}
	profile := r.URL.Query().Get("profile")
	if profile != "" && snap.Profiles[profile] == nil {
		webError(w, http.StatusNotFound, "no_profile", "There is no such profile.")
		return
	}
	writeJSON(w, http.StatusOK, s.profileChange(q.host, snap, profile, nil))
}

func (s *Server) webProfile(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Profile string   `json:"profile"`
		Remove  []string `json:"remove"` // the host's own values to drop
	}
	if !webRead(w, r, &in) {
		return
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	h, snap, err := s.fresh(r.Context(), q)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if in.Profile != "" && snap.Profiles[in.Profile] == nil {
		webError(w, http.StatusUnprocessableEntity, "no_profile", "There is no such profile.")
		return
	}
	for _, n := range in.Remove {
		if _, ok := h.Values[n]; !ok {
			webError(w, http.StatusConflict, "changed", "The machine has changed. Reload the page.")
			return
		}
	}
	if a := assign(snap, in.Profile, nil, h); a.OtherKind != "" {
		webError(w, http.StatusUnprocessableEntity, "other_kind", "The profile was not changed: its release "+a.OtherKind+".")
		return
	}
	change := s.profileChange(h, snap, in.Profile, in.Remove)
	if len(change.Problems) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, webFailure{Error: "invalid", Problems: change.Problems,
			Message: fmt.Sprintf("The profile was not changed: %s of this machine would not fit it.", count(len(change.Problems), "value"))})
		return
	}
	if err := s.store.SetProfile(r.Context(), q.actor(), h.ID, in.Profile, in.Remove); err != nil {
		s.webFail(w, r, err)
		return
	}
	own := maps.Clone(h.Values)
	for _, n := range in.Remove {
		delete(own, n)
	}
	s.logLimited(h, in.Profile, snap.Commit, newlyLimited(assign(snap, h.Profile, h.Values, h), assign(snap, in.Profile, own, h)))
	s.hub.changed(h.ID)
	writeJSON(w, http.StatusOK, struct{}{})
}
