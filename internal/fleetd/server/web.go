package server

import (
	"cmp"
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/version"
)

const maxWebBody = 64 << 10

// webFailure is the body of every answer that is not a success.
type webFailure struct {
	Error    string       `json:"error"`
	Message  string       `json:"message"`
	Problems []webProblem `json:"problems,omitempty"`
}

type webProblem struct {
	Variable string `json:"variable"`
	Reason   string `json:"reason"`
}

func webError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, webFailure{Error: code, Message: message})
}

func (s *Server) webFail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrState):
		webError(w, http.StatusConflict, "changed", "The machine has changed. Reload the page.")
		return
	case errors.Is(err, errUnavailable):
		webError(w, http.StatusServiceUnavailable, "no_configuration", "There is no valid configuration yet, so this cannot be done now.")
		return
	}
	if r.Context().Err() == nil {
		s.log.Error("request failed", "route", r.Pattern, "err", err)
	}
	webError(w, http.StatusInternalServerError, "internal", "Something went wrong. Try again later.")
}

// webRead reads a JSON body. The content type is required because a page of
// another site cannot send it.
func webRead(w http.ResponseWriter, r *http.Request, v any) bool {
	return webReadLimit(w, r, v, maxWebBody)
}

// webReadLimit is webRead for a body of up to limit bytes.
func webReadLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil && t == "application/json" {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
		dec.DisallowUnknownFields()
		if dec.Decode(v) == nil {
			return true
		}
	}
	webError(w, http.StatusBadRequest, "bad_request", "The request could not be read.")
	return false
}

func (s *Server) webNotFound(w http.ResponseWriter, _ *http.Request, _ *request) {
	webError(w, http.StatusNotFound, "not_found", "Not found.")
}

func (s *Server) webPages(w http.ResponseWriter, r *http.Request, _ *request) {
	s.servePages(w, r, s.pages.ServeHTTP)
}

// servePages lets serve answer a request to read a page.
func (s *Server) servePages(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	serve(w, r)
}

type webSessionInfo struct {
	SignedIn  bool   `json:"signed_in"`
	Name      string `json:"name,omitempty"`
	Principal string `json:"principal,omitempty"`
	Staff     bool   `json:"staff"`
	MayEnroll bool   `json:"may_enroll"`
	CSRF      string `json:"csrf,omitempty"`
	// Provider is where people sign in.
	Provider string `json:"provider"`
	Version  string `json:"version"`
	// Service is the address that machines connect to, and ReleaseKeys
	// the keys that it trusts to sign releases.
	Service     string   `json:"service"`
	ReleaseKeys []string `json:"release_keys"`
	// Install is the command that installs a machine, if there is one.
	Install  string       `json:"install,omitempty"`
	Arches   []string     `json:"arches,omitempty"`
	Packages []webPackage `json:"packages,omitempty"`
	// Repository has, by format, the address of the file that adds this
	// service's repository to a machine, if the repository holds the
	// packages.
	Repository map[string]string `json:"repository,omitempty"`
	// Mac is the package for Macs. Only staff are told of one that is not
	// signed.
	Mac *webMacPackage `json:"mac,omitempty"`
	// Windows is the installation of Windows PCs. Only staff are told of one
	// whose MSI is not signed.
	Windows *webWindows `json:"windows,omitempty"`
	// Awaiting counts the machines that wait for the person's approval.
	Awaiting int `json:"awaiting,omitempty"`
	// Approves says that the person approves machines for a team or
	// institution; Admin that they are an admin of an institution.
	Approves bool `json:"approves,omitempty"`
	Admin    bool `json:"admin,omitempty"`
	// PublicBoard says that the public leaderboard is on.
	PublicBoard bool `json:"public_board,omitempty"`
	// Apps says that people may connect apps that read as them.
	Apps bool `json:"apps,omitempty"`
}

// webMacPackage is htc-zygote, htc-mac and HTCondor in one package for Macs.
type webMacPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	URL     string `json:"url"`
	Signed  bool   `json:"signed"`
}

// webWindows is htc-fleet for Windows: the MSI, the command that installs
// it, and the setup program around it.
type webWindows struct {
	Install string `json:"install"`
	Name    string `json:"name"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	URL     string `json:"url"`
	Signed  bool   `json:"signed"`
	// Setup is nil if the service has no setup program.
	Setup *webSetup `json:"setup,omitempty"`
}

// webSetup is the setup program for Windows.
type webSetup struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url"`
}

// webPackage is a package of htc-zygote that machines may install.
type webPackage struct {
	Name    string `json:"name"`
	Format  string `json:"format"` // deb or rpm
	Arch    string `json:"arch"`   // amd64 or arm64
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	URL     string `json:"url"`
}

func (s *Server) webSession(w http.ResponseWriter, r *http.Request, q *request) {
	out := webSessionInfo{Version: version.Version, Service: s.cfg.PublicURL, ReleaseKeys: []string{}, PublicBoard: s.cfg.PublicLeaderboard,
		Apps: s.cfg.MCP.Enabled}
	for _, k := range s.cfg.Keys() {
		out.ReleaseKeys = append(out.ReleaseKeys, release.FormatPublicKey(k))
	}
	if u, err := url.Parse(s.cfg.OIDC.Issuer); err == nil {
		out.Provider = u.Hostname()
	}
	if all, _, why := s.distribution(); why == "" {
		out.Install = "curl -fsSL " + s.cfg.PublicURL + "/install.sh | sh"
		for _, a := range builds.Arches {
			if all[a] != nil {
				out.Arches = append(out.Arches, a)
			}
		}
	}
	pkgs := s.packages()
	for _, p := range pkgs {
		out.Packages = append(out.Packages, webPackage{Name: p.Name, Format: p.Format, Arch: p.Arch, Version: p.Version,
			SHA256: p.SHA256, URL: s.cfg.PublicURL + packagesPath + p.Name})
	}
	out.Repository = s.repositoryOffers(pkgs)
	if err := s.readGrant(r.Context(), q); err != nil {
		s.webFail(w, r, err)
		return
	}
	if q.session != nil {
		out.SignedIn, out.Name, out.Principal = true, q.session.Name, q.session.Principal
		out.Staff, out.MayEnroll, out.CSRF = q.staff, q.mayEnroll, q.session.CSRF
	}
	if m, signed := s.macPackage(); m != nil && (signed || q.staff) {
		out.Mac = &webMacPackage{Name: m.Name, Version: cmp.Or(m.Version, version.Version), SHA256: m.SHA256,
			URL: s.cfg.PublicURL + packagesPath + m.Name, Signed: signed}
	}
	if m := s.windows; m != nil && (m.Signed || q.staff) {
		if msi, _, why := s.windowsScript(); why == "" {
			out.Windows = &webWindows{Install: "irm " + s.cfg.PublicURL + "/install.ps1 | iex", Name: msi.Name, Version: version.Version,
				SHA256: msi.SHA256, URL: s.cfg.PublicURL + packagesPath + msi.Name, Signed: m.Signed}
			if setup := s.windowsSetup(); setup != nil {
				out.Windows.Setup = &webSetup{Name: setup.Name, SHA256: setup.SHA256, URL: s.cfg.PublicURL + packagesPath + setup.Name}
			}
		}
	}
	if q.session != nil {
		if err := s.sessionRoles(r.Context(), q, &out); err != nil {
			s.webFail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) webLogout(w http.ResponseWriter, r *http.Request, q *request) {
	if err := s.store.SignOut(r.Context(), q.actor(), q.sessionID); err != nil {
		s.webFail(w, r, err)
		return
	}
	s.setCookie(w, sessionCookie, "", -1)
	writeJSON(w, http.StatusOK, struct{}{})
}

// offlineAfter is how long a silent host is taken to be reachable. Hosts
// report every five minutes.
const offlineAfter = 11 * time.Minute

// webState is a host's condition in a word and a sentence.
type webState struct {
	Key  string `json:"key"`
	Tone string `json:"tone"` // "good", "busy", "idle" or "bad"
	Text string `json:"text"`
}

// describe finds the condition that matters most.
func (s *Server) describe(h *store.Host, a *assignment) webState {
	st := s.condition(h, a)
	if st.Key == "running" {
		if why := s.poolCheck.problem(h.ID); why != "" {
			return webState{stateNotInPool, "bad", why}
		}
	}
	return st
}

// condition is a host's state as it and the configuration say, without
// what the collector of its pool says.
func (s *Server) condition(h *store.Host, a *assignment) webState {
	st := h.Status
	if st == nil {
		st = &api.Status{}
	}
	switch {
	case h.State == store.StateRevoked:
		return webState{"revoked", "idle", "Revoked. It cannot rejoin with the same key."}
	case h.State == store.StateAwaiting:
		return webState{"awaiting", "busy", "Waiting for staff approval."}
	case distressed(h) != nil:
		return webState{"distress", "bad", "Windows reported a problem: " + distressed(h).Problem}
	case a == nil:
		return webState{"unknown", "busy", "There is no valid configuration yet. The machine keeps running its current software."}
	case h.Stopped != "" && !a.ok():
		return webState{"stopped", "bad", "Nothing runs: " + h.Stopped + ". It runs again when it can be sent its profile's release, which " +
			"cannot be sent now: " + a.why() + "."}
	case !a.fits():
		return webState{"attention", "bad", "Its settings do not fit its profile: " + a.why() + ". It keeps its previous configuration."}
	case !a.ok():
		return webState{"attention", "bad", "It keeps its previous configuration: " + a.refusal(a.releaseName()) + "."}
	case h.SeenAt.IsZero():
		return webState{"new", "busy", "Not connected yet."}
	case time.Since(h.SeenAt) > offlineAfter:
		return webState{"offline", "bad", "No contact for more than " + strconv.Itoa(int(offlineAfter.Minutes())) + " minutes."}
	case st.Refused != "":
		return webState{"refused", "bad", "Refused its configuration: " + st.Refused}
	case st.RolledBack:
		return webState{"rolled-back", "bad", "The new release failed, so the machine rolled back to the previous one."}
	case slices.ContainsFunc(st.Components, func(c api.ComponentStatus) bool { return c.State == "failed" }):
		return webState{"failed", "bad", "A component of the release is failing."}
	case h.Suspended:
		return webState{"suspended", "idle", "Suspended by staff. It finishes its current work, then stops."}
	case st.OwnerPaused:
		return webState{"paused", "idle", "Paused by the owner."}
	case a.Release == nil:
		return webState{"unassigned", "idle", "No profile assigned. Nothing runs."}
	case st.Generation != a.desired(h.Suspended, s.updateFor(h)).Generation && st.Generation != a.desired(h.Suspended, hostUpdate{auto: h.AutoUpdate}).Generation:
		return webState{"updating", "busy", "Not yet running the latest configuration."}
	}
	return webState{"running", "good", "Running the latest configuration."}
}

// webHost is a host in a list.
type webHost struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	Owner     string     `json:"owner"`
	OwnerWho  webPerson  `json:"owner_person"`
	State     webState   `json:"state"`
	Hostname  string     `json:"hostname"`
	Product   string     `json:"product"`
	Arch      string     `json:"arch"`
	Profile   string     `json:"profile"`
	Release   string     `json:"release"` // what it should run
	Running   string     `json:"running"` // what it says it runs
	Paused    bool       `json:"paused"`
	Agent     webAgent   `json:"agent"`
	SeenAt    *time.Time `json:"seen_at"`
	CreatedAt time.Time  `json:"created_at"`
}

func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func display(name, principal string) string {
	if name != "" {
		return name
	}
	return principal
}

func (s *Server) assignment(h *store.Host) *assignment {
	if snap := s.snapshot(); snap != nil {
		return assign(snap, h.Profile, h.Values, h)
	}
	return nil
}

func (s *Server) summary(h *store.Host, names map[string]store.ReleaseName, who people, q *request) webHost {
	a := s.assignment(h)
	out := webHost{ID: h.ID, Label: h.Label, Owner: display(h.OwnerName, h.Owner), OwnerWho: who.show(q, h.Owner, h.OwnerName), State: s.describe(h, a),
		Hostname: h.Machine.Hostname, Product: h.Machine.Product, Arch: h.Machine.Arch, Profile: h.Profile, Agent: s.agent(h),
		SeenAt: timeOrNil(h.SeenAt), CreatedAt: h.CreatedAt}
	if a != nil && a.Release != nil {
		out.Release = a.releaseName()
	}
	if h.Status != nil {
		out.Running = releaseLabel(h.Status.ReleaseDigest, names)
		out.Paused = h.Status.OwnerPaused
	}
	return out
}

func releaseLabel(digest string, names map[string]store.ReleaseName) string {
	if digest == "" {
		return ""
	}
	if n, ok := names[digest]; ok {
		return n.Name + " " + n.Version
	}
	return "unknown release"
}

func (s *Server) webList(w http.ResponseWriter, r *http.Request, q *request, hosts []*store.Host, err error) {
	var out []webHost
	if err == nil {
		out, err = s.summaries(r.Context(), q, hosts)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"machines": out})
}

// summaries are hosts as q sees them in a list.
func (s *Server) summaries(ctx context.Context, q *request, hosts []*store.Host) ([]webHost, error) {
	names, err := s.store.ReleaseNames(ctx)
	if err != nil {
		return nil, err
	}
	who, err := s.people(ctx, owners(hosts)...)
	if err != nil {
		return nil, err
	}
	out := make([]webHost, len(hosts))
	for i, h := range hosts {
		out[i] = s.summary(h, names, who, q)
	}
	return out, nil
}

func (s *Server) webMyMachines(w http.ResponseWriter, r *http.Request, q *request) {
	hosts, err := s.store.HostsOwnedBy(r.Context(), q.session.Principal)
	s.webList(w, r, q, hosts, err)
}

func (s *Server) webFleet(w http.ResponseWriter, r *http.Request, q *request) {
	hosts, err := s.store.Hosts(r.Context())
	s.webList(w, r, q, hosts, err)
}

func owners(hosts []*store.Host) []string {
	out := make([]string, len(hosts))
	for i, h := range hosts {
		out[i] = h.Owner
	}
	return out
}

// webWaiting is a machine that waits for approval.
type webWaiting struct {
	ID        string      `json:"id"`
	Label     string      `json:"label"`
	Owner     string      `json:"owner"`
	Principal string      `json:"principal"`
	OwnerWho  webPerson   `json:"owner_person"`
	Machine   api.Machine `json:"machine"`
	SourceIP  string      `json:"source_ip"`
	CreatedAt time.Time   `json:"created_at"`
	// Thumbprint is the machine's key, which first asked at FirstSeen.
	Thumbprint string     `json:"thumbprint"`
	FirstSeen  *time.Time `json:"first_seen"`
	// AskedAt is when it began to wait; Sponsor the team or institution
	// asked to approve it, if one was.
	AskedAt time.Time   `json:"asked_at"`
	Sponsor *webSponsor `json:"sponsor"`
}

// webSponsored is an approved machine that a team or institution vouched
// for.
type webSponsored struct {
	ID       string       `json:"id"`
	Label    string       `json:"label"`
	Owner    string       `json:"owner"`
	Sponsors []webSponsor `json:"sponsors"`
	Team     *webRef      `json:"team"`
}

func (s *Server) webApprovals(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	scopes, err := s.approverScopes(ctx, q)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if !q.staff && len(scopes) == 0 {
		s.refused(r, q.actor(), store.AccessRefused, "", "approvers_only", "Only staff and approvers can do this.")
		webError(w, http.StatusForbidden, "approvers_only", "Only staff, and those who approve machines for a team or institution, can see this page.")
		return
	}
	out, err := s.awaiting(ctx, q)
	var sponsored []webSponsored
	if err == nil {
		sponsored, err = s.sponsored(ctx, scopes)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"machines": out, "sponsored": sponsored})
}

// sponsored are the approved machines that scopes vouched for, or hold now.
func (s *Server) sponsored(ctx context.Context, scopes []store.Sponsor) ([]webSponsored, error) {
	hosts, err := s.store.HostsSponsoredBy(ctx, scopes)
	var titles *scopeTitles
	if err == nil {
		titles, err = s.scopeTitles(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]webSponsored, 0, len(hosts))
	for _, h := range hosts {
		held, err := s.store.MachineSponsors(ctx, h.ID)
		if err != nil {
			return nil, err
		}
		m, err := s.store.MachineTeam(ctx, h.ID)
		if err != nil {
			return nil, err
		}
		v := webSponsored{ID: h.ID, Label: h.Label, Owner: display(h.OwnerName, "somebody"), Sponsors: []webSponsor{}}
		for _, sp := range held {
			v.Sponsors = append(v.Sponsors, *titles.ref(sp))
		}
		if m.TeamID != "" {
			v.Team = &webRef{ID: m.TeamID, Title: titles.teams[m.TeamID]}
		}
		out = append(out, v)
	}
	return out, nil
}

// sessionRoles tells the person what they may approve and appoint.
func (s *Server) sessionRoles(ctx context.Context, q *request, out *webSessionInfo) error {
	scopes, err := s.approverScopes(ctx, q)
	if err != nil {
		return err
	}
	out.Approves = len(scopes) > 0
	insts, err := s.store.Institutions(ctx)
	if err != nil {
		return err
	}
	admin, err := s.adminOf(ctx, q, insts)
	if err != nil {
		return err
	}
	out.Admin = len(admin) > 0
	if q.staff || out.Approves {
		waiting, err := s.awaitingHosts(ctx, q, scopes)
		if err != nil {
			return err
		}
		out.Awaiting = len(waiting)
	}
	return nil
}

// awaitingHosts are the machines that wait for q's approval: all of them for
// staff, else those that a team or institution q approves for was asked to
// approve.
func (s *Server) awaitingHosts(ctx context.Context, q *request, scopes []store.Sponsor) ([]*store.Host, error) {
	hosts, err := s.store.HostsAwaiting(ctx, s.cfg.Enrollment.ApprovalLifetime.D())
	if err != nil || q.staff {
		return hosts, err
	}
	titles, err := s.scopeTitles(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(hosts, func(h *store.Host) bool { return !store.Covers(scopes, h.Sponsor, titles.institutionOf) }), nil
}

// awaiting are the machines that wait for q's approval.
func (s *Server) awaiting(ctx context.Context, q *request) ([]webWaiting, error) {
	var scopes []store.Sponsor
	var err error
	if !q.staff {
		if scopes, err = s.approverScopes(ctx, q); err != nil {
			return nil, err
		}
	}
	hosts, err := s.awaitingHosts(ctx, q, scopes)
	var who people
	var titles *scopeTitles
	if err == nil {
		who, err = s.people(ctx, owners(hosts)...)
	}
	if err == nil {
		titles, err = s.scopeTitles(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]webWaiting, len(hosts))
	for i, h := range hosts {
		out[i] = webWaiting{ID: h.ID, Label: h.Label, Owner: display(h.OwnerName, h.Owner), Principal: h.Owner,
			OwnerWho: who.show(q, h.Owner, h.OwnerName), Machine: h.Machine, SourceIP: h.SourceIP, CreatedAt: h.CreatedAt,
			Thumbprint: h.Thumbprint, AskedAt: h.AskedAt, Sponsor: titles.ref(h.Sponsor)}
		if !q.staff {
			// Approvers see what staff see of the machine, but only the
			// owner's name.
			out[i].Owner, out[i].Principal, out[i].SourceIP = display(h.OwnerName, "somebody"), "", ""
		}
		c, err := s.store.ContactOf(ctx, h.Thumbprint)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if c != nil {
			out[i].FirstSeen = &c.First
		}
	}
	return out, nil
}

func (s *Server) webDecideApproval(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Approve bool `json:"approve"`
	}
	if !webRead(w, r, &in) {
		return
	}
	ctx := r.Context()
	if !s.loadMachine(w, r, q, r.PathValue("id")) {
		return
	}
	var scopes []store.Sponsor
	titles, err := s.scopeTitles(ctx)
	if err == nil && !q.staff {
		scopes, err = s.approverScopes(ctx, q)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	basis := basisFor(q, scopes, q.host.Sponsor, titles.institutionOf)
	if basis == "" {
		s.refused(r, q.actor(), store.AccessRefused, q.host.ID, "not_approver", "Only staff, or those who approve for the team or institution asked, can decide.")
		noMachine(w)
		return
	}
	switch {
	case !in.Approve && q.staff:
		err = s.store.Deny(ctx, q.actor(), q.host.ID)
	case !in.Approve:
		err = s.store.DenyAsked(ctx, q.actor(), q.host.ID, q.host.Sponsor)
	case s.lapsed(q.host):
		webError(w, http.StatusConflict, "lapsed", "The approval period for this machine has expired.")
		return
	default:
		err = s.store.ApproveHostAs(ctx, q.actor(), q.host.ID, s.cfg.Enrollment.ApprovalLifetime.D(), basis, q.host.Sponsor)
	}
	switch {
	case errors.Is(err, store.ErrState):
		webError(w, http.StatusConflict, "state", "The machine no longer waits for this approval. Reload the page.")
		return
	case errors.Is(err, store.ErrNotMember):
		webError(w, http.StatusConflict, "not_member", "The machine's owner is no longer in the team or institution asked. They can ask again.")
		return
	case err != nil:
		s.webFail(w, r, err)
		return
	}
	s.hub.changed(q.host.ID) // the machine waits for the answer
	writeJSON(w, http.StatusOK, struct{}{})
}

// webEnrollmentInfo is a machine that asks to join.
type webEnrollmentInfo struct {
	Code      string      `json:"code"`
	Machine   api.Machine `json:"machine"`
	SourceIP  string      `json:"source_ip"`
	SameIP    bool        `json:"same_ip"` // as the person's
	CreatedAt time.Time   `json:"created_at"`
	ExpiresAt time.Time   `json:"expires_at"`
	// State is "open", "expired", "refused", "awaiting", "joined" or "revoked".
	State     string `json:"state"`
	MachineID string `json:"machine_id,omitempty"` // if this person may see it
	// Sponsors are the teams and institutions that the person may ask to
	// approve the machine, while the request is open.
	Sponsors []webSponsorOption `json:"sponsors"`
}

// findEnrollment finds the request that shows a code, and its host if it has
// one.
func (s *Server) findEnrollment(ctx context.Context, code string) (*store.Enrollment, *store.Host, error) {
	signature, err := s.oauth.codes.RFC8628UserCodeSignature(ctx, code)
	if err != nil {
		return nil, nil, err
	}
	e, err := s.store.EnrollmentByUserCode(ctx, signature)
	if err != nil {
		return nil, nil, err
	}
	h, err := s.store.HostByThumbprint(ctx, e.ClientID)
	if errors.Is(err, store.ErrNotFound) {
		return e, nil, nil
	}
	return e, h, err
}

// enrollment finds the request with the code in the path, or answers.
func (s *Server) enrollment(w http.ResponseWriter, r *http.Request, q *request) (*webEnrollmentInfo, *store.Enrollment) {
	// Both the person and the network are limited, against guessing.
	if !s.codeLimit.allow(q.session.Principal) || !s.codeLimit.allow(s.clientIP(r)) {
		s.refused(r, q.actor(), store.AccessRefused, "", "too_many_codes", "Too many machines' codes were tried.")
		webError(w, http.StatusTooManyRequests, "busy", "Too many codes were tried. Wait a minute.")
		return nil, nil
	}
	code := secret.NormalizeUserCode(r.PathValue("code"))
	if code == "" {
		webError(w, http.StatusNotFound, "bad_code", "A code has eight letters, like BCDF-GHJK.")
		return nil, nil
	}
	e, h, err := s.findEnrollment(r.Context(), code)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "No machine is showing the code "+code+". Codes expire; check the code on the machine.")
		return nil, nil
	}
	if err != nil {
		s.webFail(w, r, err)
		return nil, nil
	}
	out := &webEnrollmentInfo{Code: code, Machine: e.Machine, SourceIP: e.SourceIP, SameIP: e.SourceIP == s.clientIP(r),
		CreatedAt: e.CreatedAt, ExpiresAt: e.ExpiresAt, State: "open"}
	switch {
	case h != nil:
		out.State = map[string]string{store.StateActive: "joined", store.StateAwaiting: "awaiting", store.StateRevoked: "revoked"}[h.State]
		if q.staff || h.Owner == q.session.Principal {
			out.MachineID = h.ID
		}
	case e.Status == oauth2.DeviceAuthorizeStatusDenied, e.Status == oauth2.DeviceAuthorizeStatusApproved: // and staff refused it
		out.State = "refused"
	case !e.Open(time.Now()):
		out.State = "expired"
	}
	return out, e
}

func (s *Server) webEnrollment(w http.ResponseWriter, r *http.Request, q *request) {
	e, _ := s.enrollment(w, r, q)
	if e == nil {
		return
	}
	e.Sponsors = []webSponsorOption{}
	if e.State == "open" {
		var err error
		if e.Sponsors, err = s.sponsorOptions(r.Context(), q); err != nil {
			s.webFail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, e)
}

func (s *Server) webDecideEnrollment(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Accept bool   `json:"accept"`
		Label  string `json:"label"`
		// Sponsor is the team or institution asked to approve it; nil for
		// staff.
		Sponsor *webSponsor `json:"sponsor"`
	}
	if !webRead(w, r, &in) {
		return
	}
	info, e := s.enrollment(w, r, q)
	if e == nil {
		return
	}
	if info.State != "open" {
		webError(w, http.StatusConflict, "closed", "This request is no longer open. Reload the page.")
		return
	}
	if !in.Accept {
		if _, err := s.answer(r.Context(), q.actor(), info.Code, e, nil); err != nil && !notOpen(err) {
			s.webFail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"state": "refused"})
		return
	}
	if err := s.readGrant(r.Context(), q); err != nil {
		s.webFail(w, r, err)
		return
	}
	sp := readSponsor(in.Sponsor)
	basis := ""
	switch {
	case q.grant != nil:
		basis = store.BasisGrant
	case q.mayEnroll:
		basis = store.BasisCode
	case !sp.IsZero():
		scopes, err := s.approverScopes(r.Context(), q)
		var titles *scopeTitles
		if err == nil {
			titles, err = s.scopeTitles(r.Context())
		}
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		// The owner approves for what they ask.
		basis = basisFor(&request{session: q.session}, scopes, sp, titles.institutionOf)
	}
	label := cleanText(in.Label, maxLabel)
	if label == "" {
		label = cleanText(e.Machine.Hostname, maxLabel)
	}
	if label == "" {
		label = "unnamed machine"
	}
	h, err := s.answer(r.Context(), q.actor(), info.Code, e, func(ctx context.Context) (*store.Host, error) {
		return s.store.ClaimFor(ctx, q.actor(), e, label, s.profileOfNew(s.snapshot(), &e.Machine), basis, sp)
	})
	switch {
	case errors.Is(err, store.ErrNotMember), errors.Is(err, store.ErrInvalid):
		s.sponsorError(w, r, err)
		return
	case notOpen(err):
		webError(w, http.StatusConflict, "closed", "This request is no longer open. Reload the page.")
		return
	case errors.Is(err, store.ErrTooMany):
		webError(w, http.StatusConflict, "too_many", "Too many of your machines are waiting for staff approval. Ask staff to approve or turn them down first.")
		return
	case err != nil:
		s.webFail(w, r, err)
		return
	}
	s.log.Info("a machine was claimed", "host", h.ID, "by", q.session.Principal, "state", h.State)
	state := "joined"
	if h.State == store.StateAwaiting {
		state = "awaiting"
		if sp.IsZero() {
			s.notifyWaiting(h) // staff are asked
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": state, "machine_id": h.ID})
}

const maxLabel = 80

func (s *Server) webLabel(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Label string `json:"label"`
	}
	if !webRead(w, r, &in) {
		return
	}
	label := cleanText(in.Label, maxLabel)
	if label == "" {
		webError(w, http.StatusUnprocessableEntity, "empty", "Give the machine a name.")
		return
	}
	if err := s.store.SetLabel(r.Context(), q.actor(), q.host.ID, label); err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webRevoke(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct{}
	if !webRead(w, r, &in) {
		return
	}
	if err := s.store.Revoke(r.Context(), q.actor(), q.host.ID); err != nil {
		s.webFail(w, r, err)
		return
	}
	s.hub.changed(q.host.ID)
	s.log.Info("a machine was revoked", "host", q.host.ID, "by", q.session.Principal)
	writeJSON(w, http.StatusOK, struct{}{})
}

// webAutoUpdate lets a machine install the packages of updates itself, or
// stops it. A machine that did not act on the update it was offered waits
// for its turn in the rollout once it is let.
func (s *Server) webAutoUpdate(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		On bool `json:"on"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if !installsPackages(q.host) {
		webError(w, http.StatusConflict, "no_auto_update", "This machine cannot be set to update itself here.")
		return
	}
	if err := s.store.SetAutoUpdate(r.Context(), q.actor(), q.host.ID, in.On, in.On && !updatesItself(q.host.Status)); err != nil {
		s.webFail(w, r, err)
		return
	}
	s.hub.changed(q.host.ID)
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webSuspend(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Suspended bool `json:"suspended"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if err := s.store.SetSuspended(r.Context(), q.actor(), q.host.ID, in.Suspended); err != nil {
		s.webFail(w, r, err)
		return
	}
	s.hub.changed(q.host.ID)
	writeJSON(w, http.StatusOK, struct{}{})
}

// webKey reads a public key that a person pasted, or answers.
func webKey(w http.ResponseWriter, text string) *mldsa.PublicKey {
	pub, err := release.ParsePublicKey(text)
	if err != nil {
		webError(w, http.StatusUnprocessableEntity, "bad_key", "That is not a valid public key. Copy the whole line that starts with “ml-dsa-87:”.")
		return nil
	}
	return pub
}

// webCheckKey returns the fingerprint of a key, for a person to compare before
// it is registered.
func (s *Server) webCheckKey(w http.ResponseWriter, r *http.Request, _ *request) {
	var in struct {
		PublicKey string `json:"public_key"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if pub := webKey(w, in.PublicKey); pub != nil {
		writeJSON(w, http.StatusOK, map[string]string{"fingerprint": release.Fingerprint(pub)})
	}
}

func (s *Server) webRegisterKey(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		PublicKey string `json:"public_key"`
		Label     string `json:"label"`
		Profile   string `json:"profile"`
	}
	if !webRead(w, r, &in) {
		return
	}
	label := cleanText(in.Label, maxLabel)
	pub := webKey(w, in.PublicKey)
	if pub == nil {
		return
	}
	if label == "" {
		webError(w, http.StatusUnprocessableEntity, "empty", "Give the machine a name.")
		return
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	if snap := s.snapshot(); in.Profile != "" && (snap == nil || snap.Profiles[in.Profile] == nil) {
		webError(w, http.StatusUnprocessableEntity, "no_profile", "There is no such profile.")
		return
	}
	h, err := s.store.Register(r.Context(), q.actor(), pub, label, in.Profile)
	if errors.Is(err, store.ErrTaken) {
		webError(w, http.StatusConflict, "taken", "A machine with this key is already registered.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"machine_id": h.ID})
}

type webRelease struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Epoch    int    `json:"epoch"`
	Digest   string `json:"digest"`
	KeyID    string `json:"key_id"`
	Machines int    `json:"machines"`
	// Problem says why it cannot be sent to machines, or is empty.
	Problem string `json:"problem,omitempty"`
}

type webProfile struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Release     string            `json:"release"`
	Values      map[string]string `json:"values"`
	OwnerMaySet []string          `json:"owner_may_set"`
	Machines    int               `json:"machines"`
	Default     bool              `json:"default"`
	DefaultWSL  bool              `json:"default_wsl"` // of new Windows PCs
	DefaultMac  bool              `json:"default_mac"` // of new Macs
	Host        string            `json:"host"`        // release.HostWSL if its release is for Windows PCs
	File        string            `json:"file"`
}

type webImpact struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Problem string `json:"problem,omitempty"`
}

func webSnapshot(snap *fleetrepo.Snapshot, hosts []*store.Host, defaultProfile string) ([]webRelease, []webProfile) {
	perProfile, perRelease := map[string]int{}, map[string]int{}
	for _, h := range hosts {
		if h.State == store.StateRevoked {
			continue
		}
		perProfile[h.Profile]++
		if p := snap.Profiles[h.Profile]; p != nil {
			perRelease[p.Release]++
		}
	}
	releases, profiles := []webRelease{}, []webProfile{}
	for _, n := range snap.ReleaseNames() {
		r := snap.Releases[n]
		releases = append(releases, webRelease{r.Name, r.Version, r.Epoch, r.Digest, r.Envelope.KeyID, perRelease[n], snap.Untrusted(r, time.Now())})
	}
	for _, n := range snap.ProfileNames() {
		p := snap.Profiles[n]
		profiles = append(profiles, webProfile{n, p.Description, p.Release, p.Values, p.OwnerMaySet, perProfile[n], n == defaultProfile,
			n == snap.Fleet.DefaultProfileWSL, n == snap.Fleet.DefaultProfileMac, snap.Releases[p.Release].Host, p.File})
	}
	return releases, profiles
}

// webConfigurationInfo is the configuration in force, and how the last check
// of the repository went. The members after DefaultProfile are there once a
// commit was accepted.
type webConfigurationInfo struct {
	Repository     string           `json:"repository"`
	Branch         string           `json:"branch"`
	CheckedAt      *time.Time       `json:"checked_at"`
	CheckError     string           `json:"check_error"`
	RefusedCommit  string           `json:"refused_commit"`
	RefusedReason  string           `json:"refused_reason"`
	Keys           []string         `json:"keys"`
	DefaultProfile string           `json:"default_profile"`
	Notifications  webNotifications `json:"notifications"`

	Commit   string       `json:"commit,omitzero"`
	Since    *time.Time   `json:"since,omitzero"`
	Notes    []string     `json:"notes,omitzero"` // what is wrong in the commit that does not refuse it
	Releases []webRelease `json:"releases,omitzero"`
	Profiles []webProfile `json:"profiles,omitzero"`
	Held     []webImpact  `json:"held,omitzero"`
	Refusals []webRefusal `json:"refusals"`
}

func (s *Server) webConfiguration(w http.ResponseWriter, r *http.Request, _ *request) {
	out, err := s.configuration(r.Context())
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) configuration(ctx context.Context) (*webConfigurationInfo, error) {
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	info := s.syncState()
	out := &webConfigurationInfo{Repository: s.repositoryName(), Branch: s.cfg.Git.Branch, CheckedAt: timeOrNil(info.Checked),
		CheckError: info.Failed, RefusedCommit: info.BadCommit, RefusedReason: info.BadReason, Keys: []string{},
		DefaultProfile: s.defaultProfile(s.snapshot()), Notifications: s.notifications()}
	for _, k := range s.cfg.Keys() {
		out.Keys = append(out.Keys, release.KeyID(k))
	}
	if snap := s.snapshot(); snap != nil {
		out.Releases, out.Profiles = webSnapshot(snap, hosts, s.defaultProfile(snap))
		out.Held = []webImpact{}
		for _, h := range hosts {
			if h.State != store.StateActive {
				continue
			}
			if a := assign(snap, h.Profile, h.Values, h); !a.ok() {
				out.Held = append(out.Held, webImpact{ID: h.ID, Label: h.Label, Problem: a.why()})
			}
		}
		out.Commit, out.Since = snap.Commit, timeOrNil(info.Since)
		out.Notes = append([]string{}, snap.Notes(time.Now())...)
	}
	if out.Refusals, err = s.refusals(ctx, hosts); err != nil {
		return nil, err
	}
	return out, nil
}

// webRefusal is a machine that refused what it was told to run, or rolled it
// back.
type webRefusal struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	Commit     string     `json:"commit"` // that assigned it; empty if not known
	Reason     string     `json:"reason"`
	RolledBack bool       `json:"rolled_back"`
	ReportedAt *time.Time `json:"reported_at"`
}

// refusals lists the active hosts whose last report refused their
// configuration, with the commit that assigned it.
func (s *Server) refusals(ctx context.Context, hosts []*store.Host) ([]webRefusal, error) {
	commits, err := s.store.DesiredCommits(ctx)
	if err != nil {
		return nil, err
	}
	out := []webRefusal{}
	for _, h := range hosts {
		st := h.Status
		if h.State != store.StateActive || st == nil || st.Refused == "" && !st.RolledBack {
			continue
		}
		v := webRefusal{ID: h.ID, Label: h.Label, Commit: commits[h.ID], Reason: st.Refused, RolledBack: st.RolledBack,
			ReportedAt: timeOrNil(h.StatusAt)}
		if v.Reason == "" {
			v.Reason = "The new release failed."
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) webCheckNow(w http.ResponseWriter, r *http.Request, _ *request) {
	var in struct{}
	if !webRead(w, r, &in) {
		return
	}
	s.Sync(r.Context())
	writeJSON(w, http.StatusOK, struct{}{})
}

// webPreviewBranch says what would happen if a branch were merged.
func (s *Server) webPreviewBranch(w http.ResponseWriter, r *http.Request, _ *request) {
	var in struct {
		Branch string `json:"branch"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if !config.ValidBranch(in.Branch) {
		webError(w, http.StatusUnprocessableEntity, "bad_branch", "That is not a valid branch name.")
		return
	}
	if !s.previewing.TryLock() {
		webError(w, http.StatusConflict, "busy", "Another branch is being checked. Try again in a moment.")
		return
	}
	defer s.previewing.Unlock()
	commit, files, err := s.repo.Files(r.Context(), in.Branch)
	var snap *fleetrepo.Snapshot
	if err == nil {
		snap, err = s.parse(commit, files)
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"commit": commit, "refused_reason": err.Error()})
		return
	}
	hosts, err := s.store.Hosts(r.Context())
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	changed, held := []webImpact{}, []webImpact{}
	for _, i := range impacts(s.snapshot(), snap, hosts) {
		v := webImpact{ID: i.Host.ID, Label: i.Host.Label, From: i.From, To: i.To, Problem: i.Problem}
		if i.Problem != "" {
			held = append(held, v)
		} else {
			changed = append(changed, v)
		}
	}
	releases, profiles := webSnapshot(snap, hosts, s.defaultProfile(snap))
	writeJSON(w, http.StatusOK, map[string]any{"commit": commit, "changed": changed, "held": held,
		"releases": releases, "profiles": profiles, "notes": append([]string{}, snap.Notes(time.Now())...)})
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
