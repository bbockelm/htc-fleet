package server

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// signInVia signs a person in through the identity provider.
func (f *fleet) signInVia(user string) *browser {
	f.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.signInWith(&http.Client{Transport: f.web, Jar: jar}, user, "/")
	base, _ := url.Parse(f.url)
	b := &browser{f: f}
	for _, k := range jar.Cookies(base) {
		if k.Name == sessionCookie {
			b.cookie = k.Value
		}
	}
	if b.cookie == "" {
		f.t.Fatalf("%s is not signed in", user)
	}
	return b
}

func (p *browser) me() webMeInfo {
	p.f.t.Helper()
	var m webMeInfo
	p.get("/me", &m)
	return m
}

func groupNames(gs []webMeGroup, keep func(webMeGroup) bool) []string {
	out := []string{}
	for _, g := range gs {
		if keep(g) {
			out = append(out, g.Name)
		}
	}
	return out
}

func TestMe(t *testing.T) {
	f := newFleet(t)
	all := func(webMeGroup) bool { return true }

	// In an enroll group and in one that does not matter.
	m := f.signInVia("olive").me()
	if m.Principal != "http://"+idpAddr+",olive" || m.Name != "Olive" || m.Staff || !m.MayEnroll || m.Provider == "" || m.IdentityClaim != "sub" ||
		m.GroupsClaim != "groups" || !m.Recorded || m.StaffGroups != nil || m.EnrollGroups != nil ||
		len(m.MatchedStaff) != 0 || !slices.Equal(m.MatchedEnroll, []string{"members"}) {
		t.Errorf("olive: %+v", m)
	}
	if got := groupNames(m.Groups, all); !slices.Equal(got, []string{"members", "unrelated"}) {
		t.Errorf("olive's groups: %v", got)
	}
	if got := groupNames(m.Groups, func(g webMeGroup) bool { return g.Enroll && !g.Staff }); !slices.Equal(got, []string{"members"}) {
		t.Errorf("olive's groups that count: %v", got)
	}
	if !slices.Equal(m.Claims, []string{"email", "eppn", "groups", "name", "preferred_username", "sub"}) {
		t.Errorf("olive's claims: %v", m.Claims)
	}
	if m.IDToken != idTokenRead || m.GroupsFrom != groupsFromUserinfo || !slices.Equal(m.IDTokenClaims, []string{"aud", "exp", "iat", "iss", "sub"}) {
		t.Errorf("olive's ID token: %+v", m)
	}
	if m.Email != "olive@example.org" || m.EPPN != "olive@example.edu" {
		t.Errorf("olive's labels: %+v", m)
	}
	if !m.SignedInAt.Before(m.IdleEndsAt) || m.IdleEndsAt.After(m.EndsAt) || m.EndsAt.Sub(m.SignedInAt) != 8*time.Hour || m.Version == "" {
		t.Errorf("olive's times: %+v", m)
	}
}

func TestMeStaff(t *testing.T) {
	f := newFleet(t)
	// With the groups sent twice, under two names.
	m := f.signInVia("stan").me()
	if !m.Staff || !m.MayEnroll || !slices.Equal(m.MatchedStaff, []string{"staff"}) || !slices.Contains(m.Claims, "isMemberOf") ||
		!slices.Equal(m.StaffGroups, []string{"staff"}) || !slices.Equal(m.EnrollGroups, []string{"members"}) ||
		!slices.Equal(groupNames(m.Groups, func(g webMeGroup) bool { return g.Staff }), []string{"staff"}) {
		t.Errorf("stan: %+v", m)
	}
}

func TestMeWithoutGroups(t *testing.T) {
	f := newFleet(t)
	// Someone the provider sends no groups for.
	m := f.signInVia("nemo").me()
	if m.Staff || m.MayEnroll || !m.Recorded || len(m.Groups) != 0 || slices.Contains(m.Claims, "groups") || !slices.Contains(m.Claims, "sub") ||
		len(m.MatchedStaff)+len(m.MatchedEnroll) != 0 || m.GroupsFrom != "" || m.IDToken != idTokenRead {
		t.Errorf("nemo: %+v", m)
	}
	(&browser{f: f}).expect(401, "GET", "/me", nil, nil)
}

// A group that cannot be shown as it is is marked, and does not count.
func TestMeCleansGroups(t *testing.T) {
	f := newFleet(t)
	b := f.signIn("rita", "members")
	id, err := f.srv.store.CreateSession(t.Context(), b.who, []string{"members"}, store.Sent{Groups: []string{"members", "staff\u202e", "x\u0000y"}})
	if err != nil {
		t.Fatal(err)
	}
	b.cookie = id
	m := b.me()
	want := []webMeGroup{{Name: "members", Enroll: true}, {Name: "staff", Altered: true}, {Name: "xy", Altered: true}}
	if !slices.Equal(m.Groups, want) || m.Staff {
		t.Errorf("%+v", m.Groups)
	}
}

// Groups that only the ID token has are read from it, and the page says so.
func TestMeGroupsFromIDToken(t *testing.T) {
	f := newFleet(t)
	m := f.signInVia("ida").me()
	if !m.MayEnroll || m.GroupsFrom != groupsFromIDToken || slices.Contains(m.Claims, "groups") || !slices.Contains(m.IDTokenClaims, "groups") ||
		!slices.Equal(m.MatchedEnroll, []string{"members"}) || !slices.Equal(groupNames(m.Groups, func(g webMeGroup) bool { return g.Enroll }), []string{"members"}) {
		t.Errorf("%+v", m)
	}
}

// When userinfo has groups, those in the ID token never count.
func TestMeGroupsFromUserinfoFirst(t *testing.T) {
	f := newFleet(t)
	m := f.signInVia("uma").me()
	if m.Staff || m.GroupsFrom != groupsFromUserinfo || !slices.Equal(groupNames(m.Groups, func(webMeGroup) bool { return true }), []string{"unrelated"}) {
		t.Errorf("%+v", m)
	}
}

// A group is kept cut to maxField, and a configured name as long still
// counts, marked as both cut and counting, once.
func TestMeLongGroups(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.OIDC.EnrollGroups = []string{longGroup} })
	m := f.signInVia("lena").me()
	cut := longGroup[:maxField] + "…"
	want := []webMeGroup{{Name: cut, Altered: true, Enroll: true}, {Name: "members"}}
	if !m.MayEnroll || !slices.Equal(m.Groups, want) {
		t.Errorf("%+v", m.Groups)
	}
}

func TestClaimNames(t *testing.T) {
	claims := map[string]any{"b\t": 1, "b\u0000": 1, "a": 1, "": 1, "\u0000": 1}
	for i := range maxClaims + 50 {
		claims[fmt.Sprintf("z%03d", i)] = 1
	}
	got := claimNames(claims)
	if len(got) != maxClaims || got[0] != "a" || got[1] != "b" || got[2] != "z000" || got[maxClaims-1] != fmt.Sprintf("z%03d", maxClaims-3) {
		t.Errorf("%d %q", len(got), got)
	}
}
