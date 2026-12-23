package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/notify"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/release"
)

// syncState is what the configuration page shows about the last check.
type syncState struct {
	Checked   time.Time // last time the repository answered
	Failed    string    // why the last check did not work, if it did not
	BadCommit string    // the newest commit, if it was refused
	BadReason string
	Since     time.Time // when the commit in force was accepted
}

func (s *Server) syncState() syncState {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.syncInfo
}

func (s *Server) setSync(fn func(*syncState)) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	fn(&s.syncInfo)
}

func (s *Server) snapshot() *fleetrepo.Snapshot { return s.snap.Load() }

// defaultProfile is the profile of a new host under snap: that of its
// fleet.conf or fleet.json, or else the configuration file's if snap has that profile.
func (s *Server) defaultProfile(snap *fleetrepo.Snapshot) string {
	switch {
	case snap == nil:
		return ""
	case snap.Fleet.DefaultProfile != "":
		return snap.Fleet.DefaultProfile
	case snap.Profiles[s.cfg.DefaultProfile] != nil:
		return s.cfg.DefaultProfile
	}
	return ""
}

// profileOfNew is the profile of a new machine: defaultProfile, or that for
// Windows PCs or Macs, and none if its release is for another kind of machine.
func (s *Server) profileOfNew(snap *fleetrepo.Snapshot, m *api.Machine) string {
	name := s.defaultProfile(snap)
	switch {
	case snap == nil:
	case m.Host == release.HostWSL && snap.Fleet.DefaultProfileWSL != "":
		name = snap.Fleet.DefaultProfileWSL
	case strings.HasPrefix(m.Platform, "darwin/") && snap.Fleet.DefaultProfileMac != "":
		name = snap.Fleet.DefaultProfileMac
	}
	if name == "" || otherKind(snap.Releases[snap.Profiles[name].Release].Release, m) != "" {
		return ""
	}
	return name
}

// warnDefaultProfile says so if snap leaves the default profile to the
// configuration file.
func (s *Server) warnDefaultProfile(snap *fleetrepo.Snapshot) {
	switch {
	case snap.Fleet.DefaultProfile != "" || s.cfg.DefaultProfile == "":
	case snap.Profiles[s.cfg.DefaultProfile] == nil:
		s.log.Warn("default_profile in the configuration file names no profile of the commit in force, so new machines get none; "+
			"set FLEET_DEFAULT_PROFILE in the repository's fleet.conf", "default_profile", s.cfg.DefaultProfile, "commit", snap.Commit)
	default:
		s.log.Warn("the repository sets no default profile, so the one in the configuration file is used; "+
			"set FLEET_DEFAULT_PROFILE in the repository's fleet.conf", "default_profile", s.cfg.DefaultProfile)
	}
}

// parse checks a commit's files with the service's keys, for its address.
func (s *Server) parse(commit string, files map[string][]byte) (*fleetrepo.Snapshot, error) {
	return fleetrepo.ParseFor(commit, files, s.cfg.Keys(), s.cfg.PublicURL, time.Now())
}

// loadConfiguration puts the stored commit back in force. It is checked again
// because the trusted keys may have changed.
func (s *Server) loadConfiguration(ctx context.Context) error {
	c, err := s.store.Configuration(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	snap, err := s.parse(c.Commit, c.Files)
	if err != nil {
		s.log.Error("the stored configuration is no longer valid", "commit", c.Commit, "err", err)
		s.setSync(func(i *syncState) { i.BadCommit, i.BadReason = c.Commit, err.Error() })
		return nil
	}
	s.snap.Store(snap)
	s.setSync(func(i *syncState) { i.Since = c.At })
	s.warnDefaultProfile(snap)
	return nil
}

// follow checks the repository at once, then at each interval or prompt.
func (s *Server) follow(ctx context.Context) {
	t := time.NewTicker(s.poll)
	defer t.Stop()
	for {
		s.Sync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.prompt:
		}
	}
}

// promptSync asks follow for a check soon.
func (s *Server) promptSync() {
	select {
	case s.prompt <- struct{}{}:
	default:
	}
}

// Sync checks the repository once and applies a new commit if it is good.
func (s *Server) Sync(ctx context.Context) {
	s.syncing.Lock()
	defer s.syncing.Unlock()
	err := s.sync(ctx)
	if ctx.Err() != nil {
		return
	}
	s.setSync(func(i *syncState) {
		i.Failed = ""
		if err != nil {
			i.Failed = err.Error()
		} else {
			i.Checked = time.Now()
		}
	})
	if err != nil {
		s.log.Warn("checking the repository failed", "err", err)
	}
}

func (s *Server) sync(ctx context.Context) error {
	branch := s.cfg.Git.Branch
	head, err := s.repo.Head(ctx, branch)
	if err != nil {
		return err
	}
	if snap := s.snapshot(); snap != nil && snap.Commit == head {
		s.setSync(func(i *syncState) { i.BadCommit, i.BadReason = "", "" })
		return nil
	}
	if s.syncState().BadCommit == head && s.refusedHere {
		return nil // refused already
	}
	commit, files, err := s.repo.Files(ctx, branch)
	// Only what is wrong with the commit itself refuses it; the next check
	// tries again after any other failure.
	if err != nil && !errors.As(err, new(*fleetrepo.ContentError)) {
		return err
	}
	var snap *fleetrepo.Snapshot
	if err == nil {
		snap, err = s.parse(commit, files)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return s.refuse(ctx, commit, err)
	}
	return s.apply(ctx, snap)
}

func (s *Server) refuse(ctx context.Context, commit string, reason error) error {
	s.refusedHere = true
	s.setSync(func(i *syncState) { i.BadCommit, i.BadReason = commit, reason.Error() })
	s.log.Warn("refused a commit", "commit", commit, "reason", reason.Error())
	if last, err := s.store.LastAudit(ctx, store.CommitRefused); err != nil || strings.HasPrefix(last, commit) {
		return err // noted before a restart
	}
	why := truncate(reason.Error(), maxMessage)
	if err := s.store.Audit(ctx, store.Service, store.CommitRefused, "", commit+": "+why, store.Fields{"Commit": commit, "Reason": why}); err != nil {
		return err
	}
	s.notify.Notify(notify.Notice{Kind: notify.CommitRefused, Name: "Commit " + commit[:min(12, len(commit))], Detail: why})
	return nil
}

func (s *Server) apply(ctx context.Context, snap *fleetrepo.Snapshot) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return err
	}
	changed, held, limits := 0, []impact{}, []impact{}
	for _, i := range impacts(s.snapshot(), snap, hosts) {
		if i.Problem == "" {
			changed++
		} else {
			held = append(held, i)
		}
		if len(i.Limited) > 0 && i.Problem == "" {
			limits = append(limits, i)
		}
	}
	names := make([]store.ReleaseName, 0, len(snap.Releases))
	for _, r := range snap.Releases {
		names = append(names, store.ReleaseName{Digest: r.Digest, Name: r.Name, Version: r.Version})
	}
	detail := fmt.Sprintf("%s: %s changed", snap.Commit, count(changed, "machine"))
	if len(held) > 0 {
		detail += fmt.Sprintf(", %s kept on the previous configuration", count(len(held), "machine"))
	}
	if err := s.store.SaveConfiguration(ctx, snap.Commit, snap.Files, names, detail+".",
		store.Fields{"Commit": snap.Commit, "Changed": changed, "Held": len(held)}); err != nil {
		return err
	}
	s.snap.Store(snap)
	s.setSync(func(i *syncState) { i.BadCommit, i.BadReason, i.Since = "", "", time.Now() })
	s.log.Info("accepted a commit", "commit", snap.Commit, "changed", changed, "held", len(held))
	for _, i := range held {
		s.log.Warn("a machine keeps its previous configuration", "commit", snap.Commit, "host", i.Host.ID, "label", i.Host.Label,
			"problem", i.Problem)
	}
	for _, i := range limits {
		s.logLimited(i.Host, i.Host.Profile, snap.Commit, i.Limited)
	}
	s.warnDefaultProfile(snap)
	s.hub.allChanged()
	s.updateSoon()
	return nil
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
