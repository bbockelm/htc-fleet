package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/release"
)

func open(t *testing.T) *Store {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a b?.db")
	s, err := Open(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	return s
}

func TestAuditIsAppendOnly(t *testing.T) {
	s := open(t)
	if err := s.Audit(t.Context(), Service, MachineRenamed, "h", "detail", nil); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`UPDATE audit SET actor = 'x'`, `DELETE FROM audit`} {
		if _, err := s.db.ExecContext(t.Context(), q); err == nil {
			t.Errorf("%s worked", q)
		}
	}
	if log, err := s.AuditLog(t.Context(), AuditFilter{Limit: 10}); err != nil || len(log) != 1 || log[0].Actor != Service {
		t.Errorf("%+v %v", log, err)
	}
}

// Secrets are not in the database, not even in its free pages.
func TestSecretsAreHashed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	a := Actor{Principal: "p", Name: "P"}
	lim := EnrollLimits{CodeLifetime: time.Minute, ApprovalLifetime: time.Hour, MaxPerSource: 5, MaxTotal: 5, PollSeconds: 5}
	e, device, err := s.Enroll(ctx, key.PublicKey(), api.Machine{}, "192.0.2.1", "192.0.2.1", lim)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Claim(ctx, a, e.UserCode, "l", "p", true, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	access, err := s.IssueAccess(ctx, h.ID, "192.0.2.1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.CreateSession(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(name) //nolint:gosec // in a test's directory
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for what, v := range map[string]string{"device code": device, "access token": access, "session": session} {
			if contains(data, v) {
				t.Errorf("%s holds the %s", name, what)
			}
		}
		if name == path && !contains(data, h.ID) {
			t.Error("the search does not work")
		}
	}
}

func contains(data []byte, s string) bool {
	for i := 0; i+len(s) <= len(data); i++ {
		if string(data[i:i+len(s)]) == s {
			return true
		}
	}
	return false
}
