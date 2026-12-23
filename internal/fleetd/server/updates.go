package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/notify"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

// updateEvery is how often the service looks whether more hosts are due for
// an update.
const updateEvery = time.Minute

// updateState is the update of htc-zygote that there is to offer.
type updateState struct {
	update  *builds.Update // nil if there is none
	problem string         // why there is none
	rollout *store.Rollout
}

// followUpdates offers the update to more hosts as they become due.
func (s *Server) followUpdates(ctx context.Context) {
	t := time.NewTicker(updateEvery)
	defer t.Stop()
	for {
		if err := s.advanceUpdate(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("offering the update of htc-zygote", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.promptUpdate:
		}
	}
}

// updateSoon asks followUpdates to look now.
func (s *Server) updateSoon() {
	select {
	case s.promptUpdate <- struct{}{}:
	default:
	}
}

// readUpdate finds the update beside the builds, which may have been replaced.
func (s *Server) readUpdate(ctx context.Context) (*updateState, error) {
	old := s.update.Load()
	st := &updateState{}
	var err error
	if st.update, err = s.builds.Update(s.cfg.Keys()); err != nil {
		st.problem = err.Error()
	} else if st.update == nil {
		st.problem = "this service was set up without builds of htc-zygote"
	}
	if st.update != nil {
		if st.rollout, err = s.store.Rollout(ctx, st.update.Digest, st.update.Version); err != nil {
			return nil, err
		}
	}
	if old == nil || old.problem != st.problem || (st.update != nil && old.update.Digest != st.update.Digest) {
		if st.update != nil {
			s.log.Info("there is an update of htc-zygote to offer", "version", st.update.Version, "epoch", st.update.Epoch)
		} else {
			s.log.Warn("no update of htc-zygote is offered", "reason", st.problem)
		}
	}
	s.update.Store(st)
	return st, nil
}

// advanceUpdate stops the update if it fails on several hosts, and otherwise
// offers it to those that are due.
func (s *Server) advanceUpdate(ctx context.Context) error {
	s.updating.Lock()
	defer s.updating.Unlock()
	st, err := s.readUpdate(ctx)
	snap := s.snapshot()
	if err != nil || st.update == nil || snap == nil || !st.rollout.StoppedAt.IsZero() {
		return err
	}
	rules := snap.Fleet.Updates
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return err
	}
	digest := st.update.Digest
	var failing []string
	for _, h := range hosts {
		if updateFailed(h, st.update) {
			failing = append(failing, h.Label)
		}
	}
	if len(failing) >= rules.StopAfter {
		reason := fmt.Sprintf("%s could not install it: %s", count(len(failing), "machine"), truncate(strings.Join(failing, ", "), maxField))
		if err := s.store.StopUpdate(ctx, st.rollout, reason); err != nil {
			return err
		}
		s.log.Warn("stopped the update of htc-zygote", "version", st.update.Version, "reason", reason)
		s.notify.Notify(notify.Notice{Kind: notify.UpdateStopped, Name: "Version " + st.update.Version, Detail: reason})
		_, err := s.readUpdate(ctx)
		s.hub.allChanged()
		return err
	}
	free, queue, total := s.updateQueue(hosts, digest, rules.For)
	if len(free) > 0 {
		if err := s.store.Offer(ctx, digest, st.update.Version, free, time.Time{}); err != nil {
			return err
		}
	}
	n, next := due(time.Now(), st.rollout.LastOffer, rules.Spread.D(), total)
	if n = min(n, len(queue)); n > 0 {
		if err := s.store.Offer(ctx, digest, st.update.Version, queue[:n], next); err != nil {
			return err
		}
		s.log.Info("offered the update of htc-zygote", "version", st.update.Version, "machines", n, "waiting", len(queue)-n)
	}
	for _, id := range slices.Concat(free, queue[:n]) {
		s.hub.changed(id)
	}
	return nil
}

// updateFailed reports whether a host could not install the update that it
// was offered. A report from before the offer is about an earlier try.
func updateFailed(h *store.Host, u *builds.Update) bool {
	return h.State == store.StateActive && h.Offered == u.Digest && updatesItself(h.Status) &&
		h.Status.UpdateError != "" && h.Status.UpdateDigest == u.Digest && h.StatusAt.After(h.OfferedAt) && !runsUpdate(h, u)
}

// runsUpdate reports whether a host runs the update. What a host from before
// api.Status.InstallProblem then says about it is about its installation.
func runsUpdate(h *store.Host, u *builds.Update) bool {
	return h.Status != nil && h.Machine.Zygote == u.Version && h.Status.UpdateDigest == u.Digest
}

// installProblem is what a host says is wrong with how htc-zygote is
// installed.
func (s *Server) installProblem(h *store.Host) string {
	if h.Status == nil {
		return ""
	}
	if h.Status.InstallProblem != "" {
		return h.Status.InstallProblem
	}
	if st := s.update.Load(); st != nil && st.update != nil && runsUpdate(h, st.update) {
		return h.Status.UpdateError
	}
	return ""
}

// updateQueue sorts the hosts that have yet to be offered an update into
// those that will not act on it, and the others in the order of their turn.
// total is how many hosts take turns, with those that had theirs.
func (s *Server) updateQueue(hosts []*store.Host, digest string, included func(profile string) bool) (free, queue []string, total int) {
	for _, h := range hosts {
		if h.State != store.StateActive || h.Status == nil || !included(h.Profile) {
			continue
		}
		acts := takesTurn(h)
		if acts {
			total++
		}
		switch {
		case h.Offered == digest:
		case !acts:
			free = append(free, h.ID)
		case time.Since(h.SeenAt) <= offlineAfter:
			queue = append(queue, h.ID)
		}
	}
	// A different order for each update, so that it is not always the same
	// hosts that go first.
	turn := func(id string) string {
		sum := sha256.Sum256([]byte(digest + id))
		return string(sum[:])
	}
	slices.SortFunc(queue, func(a, b string) int { return strings.Compare(turn(a), turn(b)) })
	return free, queue, total
}

// due returns how many hosts may be offered an update now, if total are to
// be reached in the time spread, and the moment up to which that counts. Time
// in which the service did not run is not made up for. A last offer after now
// means that the clock went back, and counts as one long ago.
func due(now, last time.Time, spread time.Duration, total int) (int, time.Time) {
	if total == 0 {
		return 0, last
	}
	each := max(spread/time.Duration(total), time.Millisecond)
	if earliest := now.Add(-each - 2*updateEvery); last.Before(earliest) || last.After(now) {
		last = earliest
	}
	n := now.Sub(last) / each
	return int(n), last.Add(n * each)
}

// updatesItself reports whether a host installs the updates that it is
// offered.
func updatesItself(st *api.Status) bool {
	return st != nil && (st.SelfUpdate == api.SelfUpdateOn || api.InstallsPackages(st.SelfUpdate))
}

// isMac reports whether a host is a Mac.
func isMac(h *store.Host) bool { return strings.HasPrefix(h.Machine.Platform, "darwin/") }

// installsPackages reports whether a host installs the packages of updates
// itself where it is let: a Mac, or a Linux machine whose htc-zygote is a
// package and that says it does.
func installsPackages(h *store.Host) bool {
	return isMac(h) || h.Status != nil && h.Status.PackageUpdates
}

// takesTurn reports whether a host acts on the update that it is offered, or
// will once it takes up that its owner let it install packages.
func takesTurn(h *store.Host) bool {
	return updatesItself(h.Status) || h.AutoUpdate && installsPackages(h) && h.Status != nil && h.Status.SelfUpdate == api.SelfUpdatePackage
}

// hostUpdate is what a host is told of updates of htc-zygote.
type hostUpdate struct {
	update, packages *release.Envelope
	auto             bool
}

func (u hostUpdate) fill(d *api.Desired) {
	d.Update, d.Packages, d.AutoUpdate = u.update, u.packages, u.auto
}

// updateFor is the update for a host, and, for a machine that installs the
// update's package because its owner lets it here or its own settings say
// so, the signed list of packages.
func (s *Server) updateFor(h *store.Host) hostUpdate {
	u := hostUpdate{update: s.offer(h), auto: h.AutoUpdate}
	local := h.Status != nil && h.Status.SelfUpdate == api.SelfUpdatePackageLocal
	if st := s.update.Load(); (u.auto || local) && u.update != nil {
		u.packages = st.update.PackageList
	}
	return u
}

// offer is the update for a host, or nil.
func (s *Server) offer(h *store.Host) *release.Envelope {
	st, snap := s.update.Load(), s.snapshot()
	if st == nil || st.update == nil || snap == nil || h.Offered != st.update.Digest ||
		!st.rollout.StoppedAt.IsZero() || !snap.Fleet.Updates.For(h.Profile) {
		return nil
	}
	return st.update.Envelope
}

// webAgent is the htc-zygote of a host.
type webAgent struct {
	Version string `json:"version"`
	// Current says whether that is the version the service has. It is nil if
	// either is unknown.
	Current *bool `json:"current"`
	// Offered is the version that the service has, if the host runs another.
	Offered string `json:"offered,omitempty"`
	Updates string `json:"updates"` // api.SelfUpdate*, or "" if unknown
	Text    string `json:"text"`    // how it is updated
	Error   string `json:"error,omitempty"`
	// Last is the last update that the machine installed itself.
	Last *api.Updated `json:"last,omitempty"`
	// Package says that the machine installs the packages of updates itself
	// where it is let.
	Package bool `json:"package,omitempty"`
}

func (s *Server) agent(h *store.Host) webAgent {
	out := webAgent{Version: h.Machine.Zygote}
	st := s.update.Load()
	if st != nil && st.update != nil && out.Version != "" {
		same := out.Version == st.update.Version
		out.Current = &same
		if !same {
			out.Offered = st.update.Version
		}
	}
	if h.Status == nil || h.State != store.StateActive {
		return out
	}
	out.Updates, out.Error, out.Last, out.Package = h.Status.SelfUpdate, h.Status.UpdateError, h.Status.Updated, installsPackages(h)
	if d := h.Status.UpdateDigest; d != "" && st != nil && st.update != nil && (d != st.update.Digest || runsUpdate(h, st.update)) {
		out.Error = "" // it is about an update that is no longer offered, or about the installation
	}
	switch out.Updates {
	case api.SelfUpdatePackage:
		out.Text = "Updated by the package manager."
		if isMac(h) {
			out.Text = "Updated by installing a newer package."
		}
		if out.Package && h.AutoUpdate {
			out.Text = "Updates turned on here, but the machine does not update itself yet."
		}
	case api.SelfUpdateOff:
		out.Text = "Updates turned off by the owner."
		if out.Package && h.AutoUpdate {
			out.Text = "Updates turned on here, but this machine's own settings keep it from updating itself."
		}
	case api.SelfUpdateOn, api.SelfUpdatePackageOn, api.SelfUpdatePackageLocal:
		out.Text = "Updates automatically."
		if out.Current == nil || *out.Current {
			break
		}
		switch snap := s.snapshot(); {
		case !st.rollout.StoppedAt.IsZero():
			out.Text = "Updates automatically. The update to " + st.update.Version + " is stopped."
		case s.offer(h) != nil:
			out.Text = "Offered the update to " + st.update.Version + "."
		case snap != nil && snap.Fleet.Updates.For(h.Profile):
			out.Text = "Queued for the update to " + st.update.Version + "."
		default:
			out.Text = "Not included in the rollout of " + st.update.Version + "."
		}
	}
	return out
}

// webUpdateInfo is how the update of htc-zygote is going.
type webUpdateInfo struct {
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Problem string `json:"problem,omitempty"` // why there is no update

	Offer        bool     `json:"offer"` // the rules in the repository
	OnlyProfiles []string `json:"only_profiles"`
	Spread       string   `json:"spread"`
	StopAfter    int      `json:"stop_after"`

	StoppedAt *time.Time `json:"stopped_at"`
	Reason    string     `json:"stopped_reason,omitempty"`

	Current int         `json:"current"` // machines
	Behind  int         `json:"behind"`
	Offered int         `json:"offered"` // of those behind
	Package int         `json:"package"` // of those behind
	Off     int         `json:"off"`     // of those behind
	Failing []webImpact `json:"failing"`
}

func (s *Server) webUpdates(w http.ResponseWriter, r *http.Request, _ *request) {
	out, err := s.updateInfo(r.Context())
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) updateInfo(ctx context.Context) (*webUpdateInfo, error) {
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	out := &webUpdateInfo{OnlyProfiles: []string{}, Failing: []webImpact{}}
	if snap := s.snapshot(); snap != nil {
		u := snap.Fleet.Updates
		out.Offer, out.Spread, out.StopAfter = u.Offer, u.Spread.D().String(), u.StopAfter
		out.OnlyProfiles = append(out.OnlyProfiles, u.OnlyProfiles...)
	}
	if st := s.update.Load(); st.update == nil {
		out.Problem = st.problem
	} else {
		out.Version, out.Digest = st.update.Version, st.update.Digest
		out.StoppedAt, out.Reason = timeOrNil(st.rollout.StoppedAt), st.rollout.Reason
	}
	for _, h := range hosts {
		if h.State != store.StateActive {
			continue
		}
		a := s.agent(h)
		if a.Error != "" {
			out.Failing = append(out.Failing, webImpact{ID: h.ID, Label: h.Label, Problem: a.Error})
		}
		if a.Current == nil {
			continue
		}
		if *a.Current {
			out.Current++
			continue
		}
		out.Behind++
		switch {
		case a.Updates == api.SelfUpdatePackage:
			out.Package++
		case a.Updates == api.SelfUpdateOff:
			out.Off++
		case s.offer(h) != nil:
			out.Offered++
		}
	}
	return out, nil
}

// updateNowRefusal is why a host may not be offered the update out of its
// turn, as an error's code and message; both are empty if it may.
func updateNowRefusal(st *updateState, snap *fleetrepo.Snapshot, h *store.Host) (code, message string) {
	switch {
	case st == nil || st.update == nil:
		return "no_update", "There is no update to offer."
	case !st.rollout.StoppedAt.IsZero():
		return "update_stopped", "The update is stopped."
	case h.State != store.StateActive || h.Status == nil:
		return "not_active", "The machine is not active."
	case snap == nil || !snap.Fleet.Updates.For(h.Profile):
		return "not_included", "This machine is not included in the update."
	case h.Machine.Zygote == st.update.Version || runsUpdate(h, st.update):
		return "current", "The machine already runs this version."
	case h.Offered == st.update.Digest:
		return "already_offered", "The machine was already offered the update."
	case !takesTurn(h):
		return "not_self_updating", "This machine does not install updates itself."
	}
	return "", ""
}

// mayUpdateNow says whether the person may have the update offered to the
// host out of its turn, and the service would.
func (s *Server) mayUpdateNow(q *request, h *store.Host) bool {
	if q.session == nil || !q.staff && h.Owner != q.session.Principal {
		return false
	}
	code, _ := updateNowRefusal(s.update.Load(), s.snapshot(), h)
	return code == ""
}

// webUpdateNow offers the update to a machine out of its turn, as its turn
// in advanceUpdate would, without moving the turns of the others.
func (s *Server) webUpdateNow(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct{}
	if !webRead(w, r, &in) {
		return
	}
	ctx := r.Context()
	s.updating.Lock()
	defer s.updating.Unlock()
	st, err := s.readUpdate(ctx)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	h, err := s.store.Host(ctx, q.host.ID)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if code, message := updateNowRefusal(st, s.snapshot(), h); code != "" {
		webError(w, http.StatusConflict, code, message)
		return
	}
	if err := s.store.OfferNow(ctx, q.actor(), st.update.Digest, st.update.Version, h.ID); err != nil {
		s.webFail(w, r, err)
		return
	}
	s.log.Info("offered the update of htc-zygote out of turn", "version", st.update.Version, "host", h.ID, "by", q.session.Principal)
	s.hub.changed(h.ID)
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webResumeUpdate(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Digest string `json:"digest"`
	}
	if !webRead(w, r, &in) {
		return
	}
	s.updating.Lock()
	err := s.store.ResumeUpdate(r.Context(), q.actor(), in.Digest)
	if err == nil {
		_, err = s.readUpdate(r.Context())
	}
	s.updating.Unlock()
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	s.updateSoon()
	writeJSON(w, http.StatusOK, struct{}{})
}
