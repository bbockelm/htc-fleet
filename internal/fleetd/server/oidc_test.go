package server

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/config"
)

func TestIDTokenClaims(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ep := &oidcEndpoints{Issuer: "https://idp.example.org"}
	p := &oidcProvider{cfg: config.OIDC{ClientID: "fleet", IdentityClaim: "sub", GroupsClaim: "groups"}}
	userinfo := map[string]any{"sub": "u1"}
	good := map[string]any{"iss": ep.Issuer, "aud": "fleet", "sub": "u1", "exp": float64(now.Unix() + 60), "groups": []any{"staff"}}
	jwt := func(claims map[string]any) string {
		body, err := json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(body) + ".c2ln"
	}
	with := func(k string, v any) map[string]any {
		c := map[string]any{}
		for kk, vv := range good {
			c[kk] = vv
		}
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return c
	}
	for _, tc := range []struct {
		name string
		raw  string
		ok   bool
	}{
		{"good", jwt(good), true},
		{"audience list", jwt(with("aud", []any{"other", "fleet"})), true},
		{"other audience", jwt(with("aud", "other")), false},
		{"audience list without us", jwt(with("aud", []any{"other"})), false},
		{"no audience", jwt(with("aud", nil)), false},
		{"other issuer", jwt(with("iss", "https://evil.example.org")), false},
		{"other person", jwt(with("sub", "u2")), false},
		{"no subject", jwt(with("sub", nil)), false},
		{"expired", jwt(with("exp", float64(now.Unix()-1))), false},
		{"no expiry", jwt(with("exp", nil)), false},
		{"empty", "", false},
		{"two parts", "a.b", false},
		{"not base64", "a.!!!.c", false},
		{"not JSON", "a." + base64.RawURLEncoding.EncodeToString([]byte("[1]")) + ".c", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := p.idTokenClaims(ep, tc.raw, userinfo, now)
			if (got != nil) != tc.ok {
				t.Fatalf("idTokenClaims = %v, want ok=%v", got, tc.ok)
			}
			if tc.ok {
				who, err := p.read(ep, map[string]any{"sub": "u1", "groups": got["groups"]})
				if err != nil || len(who.Groups) != 1 || who.Groups[0] != "staff" {
					t.Fatalf("read = %+v, %v", who, err)
				}
			}
		})
	}
}

func TestReadGroups(t *testing.T) {
	ep := &oidcEndpoints{Issuer: "https://idp.example.org"}
	p := &oidcProvider{cfg: config.OIDC{IdentityClaim: "sub", GroupsClaim: "groups"}}
	for _, tc := range []struct {
		name   string
		groups any
		want   []string
	}{
		{"list", []any{"CO:members:all", "CHTC-Staff"}, []string{"CO:members:all", "CHTC-Staff"}},
		{"comma-separated string", "CO:members:all,hub-admins, CHTC-Staff,,", []string{"CO:members:all", "hub-admins", "CHTC-Staff"}},
		{"one group", "CHTC-Staff", []string{"CHTC-Staff"}},
		{"empty string", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			who, err := p.read(ep, map[string]any{"sub": "u1", "groups": tc.groups})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(who.Groups, tc.want) {
				t.Errorf("groups = %q, want %q", who.Groups, tc.want)
			}
		})
	}
}
