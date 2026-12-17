package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

func TestSessionKeepsWhatWasSent(t *testing.T) {
	s := open(t)
	a := Actor{Principal: "https://idp.example.org,olive", Name: "Olive"}
	id, err := s.CreateSession(t.Context(), a, []string{"members"}, Sent{Groups: []string{"members", "lab"}, Claims: []string{"groups", "sub"},
		IDToken: "read", IDTokenClaims: []string{"aud", "sub"}, GroupsFrom: "userinfo"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := s.Session(t.Context(), id, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sent, err := s.SessionSent(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if sent == nil || !slices.Equal(sent.Groups, []string{"members", "lab"}) || !slices.Equal(sent.Claims, []string{"groups", "sub"}) ||
		!slices.Equal(sess.Groups, []string{"members"}) || sess.SeenAt.IsZero() || sent.IDToken != "read" ||
		!slices.Equal(sent.IDTokenClaims, []string{"aud", "sub"}) || sent.GroupsFrom != "userinfo" {
		t.Errorf("%+v %+v", sess, sent)
	}
	// Nothing sent is not the same as nothing recorded.
	id, err = s.CreateSession(t.Context(), a, nil, Sent{})
	if err != nil {
		t.Fatal(err)
	}
	if sent, err = s.SessionSent(t.Context(), id); err != nil || sent == nil || sent.Groups == nil || len(sent.Groups) != 0 {
		t.Errorf("%+v %v", sent, err)
	}
	if _, err := s.SessionSent(t.Context(), "nobody"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

// A database of an earlier version gains the new columns, and its sessions
// go on.
func TestOpenAddsColumns(t *testing.T) {
	p := filepath.Join(t.TempDir(), "old.db")
	db, err := connect(p, 1)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE sessions (id_hash TEXT PRIMARY KEY, principal TEXT NOT NULL, name TEXT NOT NULL,
		groups TEXT NOT NULL, csrf TEXT NOT NULL, created_at INTEGER NOT NULL, seen_at INTEGER NOT NULL);
		INSERT INTO sessions VALUES (?, 'p', 'n', '["staff"]', 'c', ?, ?);
		CREATE TABLE host_values (host_id TEXT NOT NULL, name TEXT NOT NULL, value TEXT NOT NULL, by_staff INTEGER NOT NULL,
		set_by TEXT NOT NULL, set_at INTEGER NOT NULL, PRIMARY KEY (host_id, name))`, secret.Hash("old"), now, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 { // and again, once they are there
		s, err := Open(p, nil)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := s.Session(t.Context(), "old", time.Hour, time.Hour)
		if err != nil || !slices.Equal(sess.Groups, []string{"staff"}) {
			t.Errorf("%+v %v", sess, err)
		}
		if sent, err := s.SessionSent(t.Context(), "old"); err != nil || sent != nil {
			t.Errorf("%+v %v", sent, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPeople(t *testing.T) {
	s := open(t)
	sign := func(principal, name, email string) {
		t.Helper()
		if _, err := s.CreateSession(t.Context(), Actor{Principal: principal, Name: name}, nil, Sent{Email: email, EPPN: "o@example.edu"}); err != nil {
			t.Fatal(err)
		}
	}
	sign("i,1", "Olive", "olive@example.org")
	sign("i,2", "Olive", "other@example.org")
	sign("i,1", "Olive Owner", "olive@example.org")
	got, err := s.People(t.Context(), []string{"i,1", "i,2", "i,3"})
	if err != nil || len(got) != 2 || got["i,1"].Name != "Olive Owner" || got["i,2"].Email != "other@example.org" || got["i,1"].EPPN != "o@example.edu" ||
		got["i,1"].FirstAt.IsZero() {
		t.Errorf("%+v %v", got, err)
	}
	found, err := s.FindPeople(t.Context(), "OLIVE", 10)
	if err != nil || len(found) != 2 {
		t.Errorf("%+v %v", found, err)
	}
	for _, q := range []string{"other@", "i,2"} {
		if found, err := s.FindPeople(t.Context(), q, 10); err != nil || len(found) != 1 || found[0].Principal != "i,2" {
			t.Errorf("%s: %+v %v", q, found, err)
		}
	}
	if found, err := s.FindPeople(t.Context(), "%", 10); err != nil || len(found) != 0 {
		t.Errorf("%%: %+v %v", found, err)
	}
}
