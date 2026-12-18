package mint

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func minter(t *testing.T) *Minter {
	t.Helper()
	m := &Minter{KeyFile: filepath.Join(t.TempDir(), "fleet"), TrustDomain: "pool.example.org", Identity: "{host}@pool.example.org",
		Scopes: []string{"ADVERTISE_STARTD"}, Lifetime: time.Hour}
	if err := CreateKey(m.KeyFile); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMint(t *testing.T) {
	m := minter(t)
	now := time.Unix(1_700_000_000, 5)
	m.Now = func() time.Time { return now }
	a, err := m.Mint("h-abc")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Mint("h-abc")
	if err != nil || a.JTI == b.JTI || a.Raw == b.Raw {
		t.Errorf("two tokens are the same: %v", err)
	}
	parts := strings.Split(a.Raw, ".")
	var header, claims map[string]any
	for i, v := range []*map[string]any{&header, &claims} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err == nil {
			err = json.Unmarshal(raw, v)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if header["kid"] != "fleet" || header["alg"] != "HS256" || claims["sub"] != "h-abc@pool.example.org" ||
		claims["iss"] != "pool.example.org" || claims["scope"] != "condor:/ADVERTISE_STARTD" ||
		claims["exp"] != float64(1_700_003_600) || claims["jti"] != a.JTI {
		t.Errorf("%v %v", header, claims)
	}
}

func TestRefusesSettings(t *testing.T) {
	for name, change := range map[string]func(*Minter){
		"no key":            func(m *Minter) { m.KeyFile = "" },
		"the pool's key":    func(m *Minter) { m.KeyFile = filepath.Join(filepath.Dir(m.KeyFile), "POOL") },
		"no scope":          func(m *Minter) { m.Scopes = nil },
		"a scope with more": func(m *Minter) { m.Scopes = []string{"READ condor:/WRITE"} },
		"no host":           func(m *Minter) { m.Identity = "all@pool.example.org" },
		"two hosts":         func(m *Minter) { m.Identity = "{host}{host}@pool.example.org" },
		"host as domain":    func(m *Minter) { m.Identity = "condor@{host}" },
		"no domain":         func(m *Minter) { m.TrustDomain = "" },
		"too long":          func(m *Minter) { m.Lifetime = 31 * 24 * time.Hour },
		"missing file":      func(m *Minter) { m.KeyFile += "x" },
		"readable by others": func(m *Minter) {
			if err := os.Chmod(m.KeyFile, 0o644); err != nil { //nolint:gosec // the point of the test
				t.Fatal(err)
			}
		},
		"short": func(m *Minter) {
			if err := os.WriteFile(m.KeyFile, []byte("short"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		m := minter(t)
		if err := m.Check(); err != nil {
			t.Fatal(err)
		}
		change(m)
		if err := m.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		} else if _, err := m.Mint("h-abc"); err == nil {
			t.Errorf("%s: minted", name)
		}
	}
	for _, id := range []string{"", "a@b", "a b", "../x", `a","scope":"x`} {
		if _, err := minter(t).Mint(id); err == nil {
			t.Errorf("host id %q was accepted", id)
		}
	}
	m := minter(t)
	if err := CreateKey(m.KeyFile); err == nil {
		t.Error("a key was overwritten")
	}
}

func TestNoDaemonScope(t *testing.T) {
	m := minter(t)
	for _, s := range []string{"DAEMON", "ADMINISTRATOR", "CONFIG", "NEGOTIATOR"} {
		m.Scopes = []string{"ADVERTISE_STARTD", s}
		if _, err := m.Mint("h-abc"); err == nil || !strings.Contains(err.Error(), "never given") {
			t.Errorf("%s: %v", s, err)
		}
	}
}
