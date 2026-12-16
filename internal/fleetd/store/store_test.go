package store

import (
	"os"
	"path/filepath"
	"testing"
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
