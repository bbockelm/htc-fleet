package server

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/version"
)

// webMeGroup is a group that the identity provider sent.
type webMeGroup struct {
	Name string `json:"name"`
	// Staff and Enroll say that the group counts, for this session, as one
	// of staff_groups or enroll_groups.
	Staff  bool `json:"staff"`
	Enroll bool `json:"enroll"`
	// Altered says that the name was shown without characters that cannot
	// be shown, or cut short.
	Altered bool `json:"altered,omitempty"`
}

type webMeGrant struct {
	By        webPerson  `json:"by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// webMeInfo is who the service takes the person to be, and why.
type webMeInfo struct {
	Principal     string `json:"principal"`
	Name          string `json:"name"`
	Email         string `json:"email,omitempty"`
	EPPN          string `json:"eppn,omitempty"`
	Provider      string `json:"provider"`
	Issuer        string `json:"issuer"`
	IdentityClaim string `json:"identity_claim"`
	GroupsClaim   string `json:"groups_claim"`
	Staff         bool   `json:"staff"`
	MayEnroll     bool   `json:"may_enroll"`
	// As configured; only staff see them.
	StaffGroups  []string `json:"staff_groups,omitempty"`
	EnrollGroups []string `json:"enroll_groups,omitempty"`
	// Those of the configured groups that this session is in.
	MatchedStaff  []string `json:"matched_staff"`
	MatchedEnroll []string `json:"matched_enroll"`
	// Grant is staff's leave to add machines without approval, if that is
	// why the person may.
	Grant *webMeGrant `json:"grant,omitempty"`
	// What the identity provider sent at sign-in. Recorded is false for a
	// session that began before the service kept it.
	Recorded bool         `json:"recorded"`
	Groups   []webMeGroup `json:"groups"`
	Claims   []string     `json:"claims"` // of the userinfo response
	// IDToken is "absent", "refused" or "read", or empty for a session
	// that began before it was recorded; IDTokenClaims are the claims of
	// one that was read.
	IDToken       string   `json:"id_token"`
	IDTokenClaims []string `json:"id_token_claims"`
	// GroupsFrom is "userinfo", "id_token", or empty if neither had the
	// groups claim.
	GroupsFrom string    `json:"groups_from"`
	SignedInAt time.Time `json:"signed_in_at"`
	IdleEndsAt time.Time `json:"idle_ends_at"` // unless it is used again
	EndsAt     time.Time `json:"ends_at"`      // at the latest
	Version    string    `json:"version"`
}

// webMe shows a person who the service takes them to be. The groups are
// their own, and are shown only to them.
func (s *Server) webMe(w http.ResponseWriter, r *http.Request, q *request) {
	o, sess := s.cfg.OIDC, q.session
	if err := s.readGrant(r.Context(), q); err != nil {
		s.webFail(w, r, err)
		return
	}
	sent, err := s.store.SessionSent(r.Context(), q.sessionID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.webFail(w, r, err)
		return
	}
	principals := []string{sess.Principal}
	if q.grant != nil {
		principals = append(principals, q.grant.By.Principal)
	}
	who, err := s.people(r.Context(), principals...)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	out := webMeInfo{Principal: sess.Principal, Name: sess.Name, Issuer: o.Issuer, IdentityClaim: o.IdentityClaim,
		GroupsClaim: o.GroupsClaim, Staff: q.staff, MayEnroll: q.mayEnroll,
		MatchedStaff: []string{}, MatchedEnroll: []string{}, Groups: []webMeGroup{}, Claims: []string{}, IDTokenClaims: []string{},
		SignedInAt: sess.CreatedAt, EndsAt: sess.CreatedAt.Add(o.SessionLifetime.D()), Version: version.Version}
	if out.IdleEndsAt = sess.SeenAt.Add(o.SessionIdle.D()); out.IdleEndsAt.After(out.EndsAt) {
		out.IdleEndsAt = out.EndsAt
	}
	if q.staff {
		out.StaffGroups, out.EnrollGroups = nonNil(o.StaffGroups), nonNil(o.EnrollGroups)
	}
	if g := q.grant; g != nil {
		out.Grant = &webMeGrant{By: who.show(q, g.By.Principal, g.By.Name), CreatedAt: g.CreatedAt, ExpiresAt: timeOrNil(g.ExpiresAt)}
	}
	if p := who[sess.Principal]; p != nil {
		out.Email, out.EPPN = p.Email, p.EPPN
	}
	if u, err := url.Parse(o.Issuer); err == nil {
		out.Provider = u.Hostname()
	}
	// As identify decides.
	for _, g := range sess.Groups {
		if slices.Contains(o.StaffGroups, g) {
			out.MatchedStaff = append(out.MatchedStaff, g)
		}
		if slices.Contains(o.EnrollGroups, g) {
			out.MatchedEnroll = append(out.MatchedEnroll, g)
		}
	}
	if sent != nil {
		out.Recorded, out.Claims = true, nonNil(sent.Claims)
		out.IDToken, out.IDTokenClaims, out.GroupsFrom = sent.IDToken, nonNil(sent.IDTokenClaims), sent.GroupsFrom
		out.Groups = sentGroups(sent.Groups, out.MatchedStaff, out.MatchedEnroll)
	}
	writeJSON(w, http.StatusOK, out)
}

// sentGroups shows the groups as they were kept at sign-in, cut to maxField,
// and marks those that count. Groups whose names are the same once cleaned
// are one.
func sentGroups(sent, staff, enroll []string) []webMeGroup {
	out := []webMeGroup{}
	at := map[string]int{}
	in := func(matched []string, g string) bool {
		return slices.ContainsFunc(matched, func(m string) bool { return truncate(m, maxField) == g })
	}
	for _, g := range sent {
		name := cleanText(g, maxField)
		w := webMeGroup{Name: name, Altered: name != g || cut(g), Staff: in(staff, g), Enroll: in(enroll, g)}
		i, ok := at[name]
		if !ok {
			at[name] = len(out)
			out = append(out, w)
			continue
		}
		out[i].Altered, out[i].Staff, out[i].Enroll = out[i].Altered || w.Altered, out[i].Staff || w.Staff, out[i].Enroll || w.Enroll
	}
	return out
}

// cut says whether truncate shortened what became s.
func cut(s string) bool {
	return len(s) > maxField-utf8.UTFMax && strings.HasSuffix(s, "…")
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
