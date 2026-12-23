package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// access says who may use a route. Its zero value is refused at startup, so
// every route states a rule.
type access int

const (
	noRule       access = iota
	anyone              // the handler makes its own checks, if it needs any, and is not told who is signed in
	visitor             // anyone, and the handler is told who is signed in, if anybody
	machine             // a host, with an access token, that staff have approved
	anyMachine          // the same, or one that waits for staff
	signedIn            // any person
	ownerOrStaff        // the machine's owner, or staff; {id} names the machine
	staffOnly
	mcpReader // a person, with an app's access token; only for mcpPath

	// byToken goes with signedIn, ownerOrStaff or staffOnly on a route that a
	// person reads with an access token instead of a session.
	byToken access = 1 << 8
)

// webPrefix is where the web interface's own API is. It is not for hosts or
// scripts, and changes with the interface.
const webPrefix = "/web/v1"

type route struct {
	method  string // "" for any
	path    string
	access  access
	handler func(http.ResponseWriter, *http.Request, *request)
}

// request is what the access check learned.
type request struct {
	host      *store.Host // for machine, anyMachine and ownerOrStaff
	session   *store.Session
	sessionID string
	staff     bool
	mayEnroll bool
	grant     *store.Grant // if that is why the person may enroll
	peer      string       // the address it came from
	app       string       // the app's client, for mcpReader
}

func (q *request) actor() store.Actor {
	return store.Actor{Principal: q.session.Principal, Name: q.session.Name, Peer: q.peer}
}

func (s *Server) routes() []route {
	rs := []route{
		{"GET", "/healthz", anyone, s.healthz},
		{"GET", "/login", anyone, s.startLogin},
		{"GET", "/login/callback", visitor, s.finishLogin},
		{"GET", "/install.sh", anyone, s.installScript},
		{"GET", "/install.ps1", anyone, s.installWindows},
		{"GET", api.DownloadPath + "{file}", anyone, s.download},
		{"GET", packagesPath + "{file}", anyone, s.downloadPackage},
		{"GET", releaseKeysPath, anyone, s.releaseKeys},
		{"GET", pkgrepo.Path + "{file}", anyone, s.repoFile},
		{"GET", pkgrepo.Path + pkgrepo.RPMDir + "/{rpm...}", anyone, s.repoContent},
		{"GET", pkgrepo.Path + pkgrepo.DebDir + "/{deb...}", anyone, s.repoContent},
		{"POST", "/webhook/git", anyone, s.webhook},

		{"GET", api.MetadataPath, anyone, s.oauthMetadata},
		{"POST", registerPath, anyone, s.oauthRegister},
		{"POST", devicePath, anyone, s.oauthDevice},
		{"POST", tokenPath, anyone, s.oauthToken},
		{"", "/oauth/", anyone, s.apiNotFound},
		{"GET", api.StatePath, anyMachine, s.apiState},
		{"GET", api.DesiredPath, machine, s.apiDesired},
		{"POST", api.StatusPath, machine, s.apiStatus},
		{"POST", api.PoolTokenPath, machine, s.apiPoolToken},
		{"POST", api.AuditPath, machine, s.apiAudit},
		{"POST", api.LogPath, machine, s.apiLogs},
		{"POST", api.DistressPath, anyone, s.apiDistress},
		{"POST", api.ActivityPath, machine, s.apiActivity},
		{"GET", api.MachinesPath, signedIn | byToken, s.apiMachines},
		{"GET", api.MachinesPath + "/{id}", ownerOrStaff | byToken, s.apiMachine},
		{"GET", api.MachinesPath + "/{id}/logs", ownerOrStaff | byToken, s.apiMachineLogs},
		{"GET", api.MachinesPath + "/{id}/logs/download", ownerOrStaff | byToken, s.apiMachineLogDownload},
		{"", "/api/", anyone, s.apiNotFound},

		{"GET", webPrefix + "/session", visitor, s.webSession},
		{"GET", webPrefix + "/me", signedIn, s.webMe},
		{"POST", webPrefix + "/logout", signedIn, s.webLogout},
		{"GET", webPrefix + "/machines", signedIn, s.webMyMachines},
		{"GET", webPrefix + "/machines/activity", signedIn, s.webMyActivity},
		{"GET", webPrefix + "/enrollments/{code}", signedIn, s.webEnrollment},
		{"POST", webPrefix + "/enrollments/{code}", signedIn, s.webDecideEnrollment},
		{"GET", webPrefix + "/tool-logins/{code}", signedIn, s.webToolLogin},
		{"POST", webPrefix + "/tool-logins/{code}", signedIn, s.webDecideToolLogin},
		{"GET", webPrefix + "/machines/{id}", ownerOrStaff, s.webMachine},
		{"GET", webPrefix + "/machines/{id}/audit", ownerOrStaff, s.webAudit},
		{"GET", webPrefix + "/machines/{id}/activity", ownerOrStaff, s.webMachineActivity},
		{"GET", webPrefix + "/machines/{id}/audit/export", ownerOrStaff, s.webAuditExport},
		{"GET", webPrefix + "/machines/{id}/logs", ownerOrStaff, s.webLogs},
		{"GET", webPrefix + "/machines/{id}/logs/download", ownerOrStaff, s.webLogDownload},
		{"POST", webPrefix + "/machines/{id}/label", ownerOrStaff, s.webLabel},
		{"POST", webPrefix + "/machines/{id}/values", ownerOrStaff, s.webValues},
		{"POST", webPrefix + "/machines/{id}/test", ownerOrStaff, s.webTest},
		{"POST", webPrefix + "/machines/{id}/revoke", ownerOrStaff, s.webRevoke},
		{"POST", webPrefix + "/machines/{id}/suspended", staffOnly, s.webSuspend},
		{"POST", webPrefix + "/machines/{id}/auto-update", ownerOrStaff, s.webAutoUpdate},
		{"POST", webPrefix + "/machines/{id}/update-now", ownerOrStaff, s.webUpdateNow},
		{"GET", webPrefix + "/machines/{id}/profile", staffOnly, s.webProfilePreview},
		{"POST", webPrefix + "/machines/{id}/profile", staffOnly, s.webProfile},
		{"GET", webPrefix + "/fleet", staffOnly, s.webFleet},
		{"GET", webPrefix + "/fleet/activity", staffOnly, s.webFleetActivity},
		{"POST", webPrefix + "/fleet/activity", staffOnly, s.webFleetActivity},
		{"POST", webPrefix + "/fleet/activity/days", staffOnly, s.webFleetDays},
		{"GET", webPrefix + "/approvals", signedIn, s.webApprovals},
		{"POST", webPrefix + "/approvals/{id}", signedIn, s.webDecideApproval},
		{"POST", webPrefix + "/machines/{id}/unenroll", signedIn, s.webUnenroll},
		{"POST", webPrefix + "/machines/{id}/sponsor", ownerOrStaff, s.webAskSponsor},
		{"GET", webPrefix + "/appointments", signedIn, s.webAppointments},
		{"GET", webPrefix + "/appointments/people", signedIn, s.webAppointable},
		{"POST", webPrefix + "/appointments", signedIn, s.webAppoint},
		{"POST", webPrefix + "/appointments/end", signedIn, s.webEndAppointment},
		{"GET", webPrefix + "/grants", staffOnly, s.webGrants},
		{"POST", webPrefix + "/grants", staffOnly, s.webGrant},
		{"POST", webPrefix + "/grants/withdraw", staffOnly, s.webWithdrawGrant},
		{"GET", webPrefix + "/people", staffOnly, s.webPeople},
		{"GET", webPrefix + "/teams", signedIn, s.webTeams},
		{"POST", webPrefix + "/teams", signedIn, s.webCreateTeam},
		{"GET", webPrefix + "/teams/{team}", signedIn, s.webTeam},
		{"POST", webPrefix + "/teams/{team}/ask", signedIn, s.webAskTeam},
		{"POST", webPrefix + "/teams/{team}/decide", signedIn, s.webDecideTeam},
		{"POST", webPrefix + "/teams/{team}/leave", signedIn, s.webLeaveTeam},
		{"POST", webPrefix + "/teams/{team}/remove", signedIn, s.webRemoveTeamMember},
		{"POST", webPrefix + "/teams/{team}/lead", signedIn, s.webTeamLead},
		{"POST", webPrefix + "/teams/{team}/visible", staffOnly, s.webTeamVisible},
		{"POST", webPrefix + "/teams/{team}/rename", staffOnly, s.webRenameTeam},
		{"POST", webPrefix + "/teams/{team}/delete", staffOnly, s.webDeleteTeam},
		{"POST", webPrefix + "/teams/{team}/institution", signedIn, s.webTeamInstitution},
		{"GET", webPrefix + "/machines/{id}/team", ownerOrStaff, s.webMachineTeamInfo},
		{"POST", webPrefix + "/machines/{id}/team", ownerOrStaff, s.webMachineTeam},
		{"GET", webPrefix + "/institutions", signedIn, s.webInstitutions},
		{"POST", webPrefix + "/institutions", staffOnly, s.webCreateInstitution},
		{"GET", webPrefix + "/institutions/{inst}", signedIn, s.webInstitution},
		{"POST", webPrefix + "/institutions/{inst}/admins", staffOnly, s.webInstitutionAdmins},
		{"POST", webPrefix + "/institutions/{inst}/rename", staffOnly, s.webRenameInstitution},
		{"POST", webPrefix + "/institutions/{inst}/delete", staffOnly, s.webDeleteInstitution},
		{"POST", webPrefix + "/institutions/{inst}/decide", signedIn, s.webDecideInstitution},
		{"POST", webPrefix + "/institutions/{inst}/remove", signedIn, s.webRemoveInstitutionTeam},
		{"GET", webPrefix + "/leaderboard", signedIn, s.webBoard},
		{"POST", webPrefix + "/leaderboard/people", staffOnly, s.webHideOnBoard},
		{"POST", webPrefix + "/me/leaderboard", signedIn, s.webSetBoardName},
		{"GET", webPrefix + "/leaderboard/teams", signedIn, s.webTeamBoard},
		{"GET", webPrefix + "/leaderboard/hours", signedIn, s.webBoardHours},
		{"GET", webPrefix + "/public/leaderboard", anyone, s.webPublicBoard},
		{"GET", webPrefix + "/public/leaderboard/hours", anyone, s.webPublicBoardHours},
		{"GET", webPrefix + "/lists", staffOnly, s.webLists},
		{"POST", webPrefix + "/lists", staffOnly, s.webApproveList},
		{"POST", webPrefix + "/lists/check", staffOnly, s.webCheckList},
		{"GET", webPrefix + "/lists/{list}", staffOnly, s.webListDetail},
		{"POST", webPrefix + "/lists/{list}/withdraw", staffOnly, s.webWithdrawList},
		{"POST", webPrefix + "/lists/{list}/withdraw-key", staffOnly, s.webWithdrawKey},
		{"POST", webPrefix + "/keys", staffOnly, s.webRegisterKey},
		{"POST", webPrefix + "/keys/check", staffOnly, s.webCheckKey},
		{"GET", webPrefix + "/configuration", staffOnly, s.webConfiguration},
		{"POST", webPrefix + "/configuration/check", staffOnly, s.webCheckNow},
		{"POST", webPrefix + "/configuration/preview", staffOnly, s.webPreviewBranch},
		{"POST", webPrefix + "/notifications/test", staffOnly, s.webTestNotification},
		{"GET", webPrefix + "/updates", staffOnly, s.webUpdates},
		{"POST", webPrefix + "/updates/resume", staffOnly, s.webResumeUpdate},
		{"GET", webPrefix + "/audit", staffOnly, s.webAudit},
		{"GET", webPrefix + "/audit/export", staffOnly, s.webAuditExport},
		{"", "/web/", anyone, s.webNotFound},

		{"", "/public/", anyone, s.pagesOfPublicBoard},
		{"", "/", anyone, s.webPages},
	}
	if s.cfg.MCP.Enabled {
		rs = append(rs, s.appRoutes()...)
	}
	return rs
}

// appRoutes are those of apps that read over MCP.
func (s *Server) appRoutes() []route {
	return []route{
		{"GET", resourceMetaPath, anyone, s.protectedResource},
		{"GET", authorizePath, anyone, s.oauthAuthorize},
		{"GET", webPrefix + "/app-logins/{id}", signedIn, s.webAppLogin},
		{"POST", webPrefix + "/app-logins/{id}", signedIn, s.webDecideAppLogin},
		{"GET", webPrefix + "/apps", signedIn, s.webAppGrants},
		{"POST", webPrefix + "/apps/{id}/revoke", signedIn, s.webRevokeAppGrant},
		// Every tool there only reads: see mcpServer.
		{"", mcpPath, mcpReader, s.serveMCP},
	}
}

func (s *Server) mux() (http.Handler, error) {
	mux := http.NewServeMux()
	for _, rt := range s.routes() {
		if err := rt.check(); err != nil {
			return nil, err
		}
		mux.HandleFunc(strings.TrimSpace(rt.method+" "+rt.path), s.guard(rt))
	}
	return mux, nil
}

// check refuses a route that the guard cannot keep safe.
func (rt route) check() error {
	switch {
	case rt.access == noRule || rt.handler == nil:
		return fmt.Errorf("route %s %s has no access rule or handler", rt.method, rt.path)
	// The guard checks the origin of a change only for a person who is
	// signed in.
	case rt.access == visitor && rt.method != http.MethodGet && rt.method != http.MethodHead:
		return fmt.Errorf("route %s %s is for visitors, which may only read", rt.method, rt.path)
	case rt.access&byToken != 0 && (rt.method != http.MethodGet || !slices.Contains([]access{signedIn, ownerOrStaff, staffOnly}, rt.access&^byToken)):
		return fmt.Errorf("route %s %s is for people's tokens, which may only read", rt.method, rt.path)
	case (rt.access == mcpReader) != (rt.path == mcpPath):
		return fmt.Errorf("route %s %s: apps' tokens are for %s only, and it is only for them", rt.method, rt.path, mcpPath)
	}
	return nil
}

// guard lets a request through to a route only if the route's rule allows it.
func (s *Server) guard(rt route) http.HandlerFunc {
	if rt.access&byToken != 0 {
		return s.tokenGuard(rt)
	}
	if rt.access == mcpReader {
		return s.mcpGuard(rt)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		q := &request{peer: s.clientIP(r)}
		if rt.access == machine || rt.access == anyMachine {
			if q.host = s.hostFromToken(w, r); q.host == nil {
				return
			}
			if rt.access == machine && q.host.State == store.StateAwaiting {
				apiError(w, http.StatusForbidden, api.ErrHostAwaiting, "staff have yet to approve this machine")
				return
			}
			rt.handler(w, r, q)
			return
		}
		// These routes do not read the session: caches may keep their
		// answers, which must not set its cookie.
		if rt.access == anyone {
			rt.handler(w, r, q)
			return
		}
		if err := s.identify(w, r, q); err != nil {
			s.webFail(w, r, err)
			return
		}
		if rt.access == visitor {
			rt.handler(w, r, q)
			return
		}
		if q.session == nil {
			webError(w, http.StatusUnauthorized, "signed_out", "Sign in to continue.")
			return
		}
		if rt.method != http.MethodGet && !fromThisSite(r, s.cfg.PublicURL, q.session) {
			s.refused(r, q.actor(), store.AccessRefused, "", "bad_origin", "The request did not come from a page of this service.")
			webError(w, http.StatusForbidden, "bad_origin", "The request did not come from this page. Reload the page and try again.")
			return
		}
		switch rt.access {
		case signedIn:
		case staffOnly:
			if !q.staff {
				s.refused(r, q.actor(), store.AccessRefused, "", "staff_only", "Only staff can do this.")
				webError(w, http.StatusForbidden, "staff_only", "Only staff can do this.")
				return
			}
			if id := r.PathValue("id"); id != "" && !s.loadMachine(w, r, q, id) {
				return
			}
		case ownerOrStaff:
			if !s.loadMachine(w, r, q, r.PathValue("id")) {
				return
			}
			if !q.staff && q.host.Owner != q.session.Principal {
				s.refused(r, q.actor(), store.AccessRefused, q.host.ID, "not_owner", "The machine belongs to someone else.")
				noMachine(w)
				return
			}
		default:
			webError(w, http.StatusForbidden, "refused", "Not allowed.")
			return
		}
		rt.handler(w, r, q)
	}
}

func noMachine(w http.ResponseWriter) {
	webError(w, http.StatusNotFound, "not_found", "There is no such machine, or it belongs to someone else.")
}

func (s *Server) loadMachine(w http.ResponseWriter, r *http.Request, q *request, id string) bool {
	h, err := s.store.Host(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		noMachine(w)
		return false
	}
	if err != nil {
		s.webFail(w, r, err)
		return false
	}
	q.host = h
	return true
}

// identify reads the session, if there is one, and what its groups allow.
// The answer sets the cookie of a live session again, to end when the
// session would. That of a session that ended is left alone: the answer may
// arrive after a new sign-in has set the cookie, and must not remove it.
func (s *Server) identify(w http.ResponseWriter, r *http.Request, q *request) error {
	id := s.cookie(r, sessionCookie)
	if id == "" {
		return nil
	}
	o := s.cfg.OIDC
	sess, err := s.store.Session(r.Context(), id, o.SessionIdle.D(), o.SessionLifetime.D())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	s.setSessionCookie(w, id, time.Until(s.sessionEnd(sess.CreatedAt, sess.SeenAt)))
	q.session, q.sessionID = sess, id
	in := func(groups []string) bool {
		return slices.ContainsFunc(sess.Groups, func(g string) bool { return slices.Contains(groups, g) })
	}
	q.staff = in(o.StaffGroups)
	q.mayEnroll = q.staff || in(o.EnrollGroups)
	return nil
}

// readGrant adds a grant from staff to what the groups allow. Only the
// handlers that decide or show whether a person may add machines without
// approval call it, so a grant, and its withdrawal, take effect at the next
// such request. A grant never makes anybody staff.
func (s *Server) readGrant(ctx context.Context, q *request) error {
	if q.session == nil || q.mayEnroll {
		return nil
	}
	g, err := s.store.GrantOf(ctx, q.session.Principal)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	q.grant, q.mayEnroll = g, true
	return nil
}

// relevant keeps the groups that the configuration mentions.
func (s *Server) relevant(groups []string) []string {
	out := []string{}
	for _, g := range groups {
		if slices.Contains(s.cfg.OIDC.StaffGroups, g) || slices.Contains(s.cfg.OIDC.EnrollGroups, g) {
			out = append(out, g)
		}
	}
	return out
}
