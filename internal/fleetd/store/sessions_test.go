package store

import (
	"bytes"
	"errors"
	"os"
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

// oldSessionsMarker is in every session of oldDatabase.
const oldSessionsMarker = "olive-was-here"

// oldDatabase makes a database of an earlier version, with sessions in plain
// columns: one in the file, and one only in its WAL, as after a crash.
func oldDatabase(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := connect(src, 1, "", "journal_mode(WAL)", "wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	marker := oldSessionsMarker
	now := time.Now().UnixMilli()
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE sessions (id_hash TEXT PRIMARY KEY, principal TEXT NOT NULL, name TEXT NOT NULL,
		groups TEXT NOT NULL, csrf TEXT NOT NULL, created_at INTEGER NOT NULL, seen_at INTEGER NOT NULL,
		sent_groups TEXT NOT NULL DEFAULT '', claims TEXT NOT NULL DEFAULT '', id_token TEXT NOT NULL DEFAULT '', groups_from TEXT NOT NULL DEFAULT '');
		CREATE TABLE host_values (host_id TEXT NOT NULL, name TEXT NOT NULL, value TEXT NOT NULL, by_staff INTEGER NOT NULL,
		set_by TEXT NOT NULL, set_at INTEGER NOT NULL, PRIMARY KEY (host_id, name));
		PRAGMA wal_checkpoint(FULL)`); err != nil {
		t.Fatal(err)
	}
	// One session in the file, and one only in the WAL.
	for i, where := range []string{"file", "wal"} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO sessions (id_hash, principal, name, groups, csrf, created_at, seen_at)
			VALUES (?, ?, 'n', '["staff"]', ?, ?, ?)`, secret.Hash(where), marker+where, marker+"csrf", now, now); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if _, err := db.ExecContext(t.Context(), `PRAGMA wal_checkpoint(FULL)`); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A copy as it is while the old version runs, as after a crash.
	p := filepath.Join(dir, "old.db")
	for _, ext := range []string{"", "-wal"} {
		b, err := os.ReadFile(src + ext) //nolint:gosec // in the test's directory
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(b, []byte(marker)) {
			t.Fatalf("the test's %q file has no session", ext)
		}
		if err := os.WriteFile(p+ext, b, 0o600); err != nil { //nolint:gosec // in the test's directory
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

// noOldSessions fails unless the database's file and WAL are clear of the
// sessions of oldDatabase.
func noOldSessions(t *testing.T, p string) {
	t.Helper()
	for _, ext := range []string{"", "-wal"} {
		b, err := os.ReadFile(p + ext) //nolint:gosec // in the test's directory
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(oldSessionsMarker)) {
			t.Errorf("the %q file still holds an old session", ext)
		}
	}
}

// A database of an earlier version gains the new columns. Its sessions, kept
// in plain columns, are dropped, also from the file and its WAL, and new ones
// work.
func TestOpenAddsColumns(t *testing.T) {
	p := oldDatabase(t)
	for i := range 2 { // and again, once they are there
		s, err := Open(p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			noOldSessions(t, p)
		}
		for _, old := range []string{"file", "wal"} {
			if _, err := s.Session(t.Context(), old, time.Hour, time.Hour); !errors.Is(err, ErrNotFound) {
				t.Errorf("the old session: %v", err)
			}
		}
		id, err := s.CreateSession(t.Context(), Actor{Principal: "p", Name: "n"}, []string{"staff"}, Sent{})
		if err != nil {
			t.Fatal(err)
		}
		if sess, err := s.Session(t.Context(), id, time.Hour, time.Hour); err != nil || !slices.Equal(sess.Groups, []string{"staff"}) {
			t.Errorf("%+v %v", sess, err)
		}
		var n int
		if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pragma_table_info('host_values') WHERE name = 'set_by_principal'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("host_values.set_by_principal: %d %v", n, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// copyDatabase copies a database's file and WAL, as a crash would leave them.
func copyDatabase(t *testing.T, from, to string) {
	t.Helper()
	for _, ext := range []string{"", "-wal"} {
		b, err := os.ReadFile(from + ext) //nolint:gosec // in the test's directory
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+ext, b, 0o600); err != nil { //nolint:gosec // in the test's directory
			t.Fatal(err)
		}
	}
}

// A wipe that is cut short after the drop, by an error or a crash, is done
// at the next start.
func TestWipeRetried(t *testing.T) {
	for _, failAt := range []string{"vacuum", "checkpoint"} {
		p := oldDatabase(t)
		crashed := filepath.Join(t.TempDir(), "crashed.db")
		wipeHook = func(step string) error {
			if step != failAt {
				return nil
			}
			copyDatabase(t, p, crashed)
			return errors.New("cut short")
		}
		s, err := Open(p, nil)
		wipeHook = nil
		if err == nil {
			_ = s.Close()
			t.Fatalf("%s: the first start did not fail", failAt)
		}
		for _, db := range []string{p, crashed} {
			s, err := Open(db, nil)
			if err != nil {
				t.Fatal(err)
			}
			noOldSessions(t, db)
			var n int
			if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pending_wipe`).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s: the wipe is still pending: %d %v", failAt, n, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// What is deleted does not stay in the file.
func TestSecureDelete(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.db")
	s, err := Open(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	const marker = "gone-after-delete"
	if err := s.SaveLogin(t.Context(), "state", Login{Verifier: marker, Next: "/"}, time.Hour, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TakeLogin(t.Context(), "state", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p) //nolint:gosec // in the test's directory
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(marker)) {
		t.Error("a deleted row is in the file")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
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
	// An underscore is itself, not any letter: "e o" and "e.o" are not "e_o".
	sign("i,3", "Lee_Otto", "lee@example.org")
	if found, err := s.FindPeople(t.Context(), "e_o", 10); err != nil || len(found) != 1 || found[0].Principal != "i,3" {
		t.Errorf("_: %+v %v", found, err)
	}
}

// Names go after a while, unless something is about the person.
func TestPrunePeople(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	for _, p := range []string{"stan", "owner", "granted", "gone"} {
		_, err := x.CreateSession(ctx, Actor{Principal: p, Name: p}, nil, Sent{})
		noErr(t, err)
	}
	x.host("h") // owned by stan
	noErr(t, x.GrantEnroll(ctx, Actor{Principal: "owner", Name: "owner"}, "granted", time.Time{}))
	keep := Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: time.Hour, Trail: time.Hour, People: 48 * time.Hour}

	x.at = x.at.Add(47 * time.Hour)
	_, err := x.CreateSession(ctx, Actor{Principal: "recent", Name: "recent"}, nil, Sent{})
	noErr(t, err)
	noErr(t, x.Prune(ctx, keep))
	if got, err := x.People(ctx, []string{"gone"}); err != nil || len(got) != 1 {
		t.Errorf("too soon: %+v %v", got, err)
	}
	x.at = x.at.Add(2 * time.Hour)
	noErr(t, x.Prune(ctx, keep))
	got, err := x.People(ctx, []string{"stan", "owner", "granted", "gone", "recent"})
	if err != nil || len(got) != 4 || got["gone"] != nil {
		t.Errorf("%+v %v", got, err)
	}
	// One with a session stays while it may last, also when names are kept
	// for less.
	x.at = x.at.Add(48 * time.Hour)
	_, err = x.CreateSession(ctx, Actor{Principal: "again", Name: "again"}, nil, Sent{})
	noErr(t, err)
	keep.People, keep.Session = time.Hour, 8*time.Hour
	x.at = x.at.Add(7 * time.Hour)
	noErr(t, x.Prune(ctx, keep))
	if got, err := x.People(ctx, []string{"again", "recent"}); err != nil || len(got) != 1 || got["again"] == nil {
		t.Errorf("%+v %v", got, err)
	}
	x.at = x.at.Add(2 * time.Hour)
	noErr(t, x.Prune(ctx, keep))
	if got, err := x.People(ctx, []string{"again"}); err != nil || len(got) != 0 {
		t.Errorf("after the session: %+v %v", got, err)
	}
}

// A session lasts while it is used, up to its lifetime. Each use a minute or
// more after the last moves its end.
func TestSessionSlides(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	const idle, lifetime = 48 * time.Hour, 30 * 24 * time.Hour
	keep := Lifetimes{SessionIdle: idle, Session: lifetime, Approval: time.Hour, RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour}
	id, err := x.CreateSession(ctx, Actor{Principal: "olive", Name: "Olive"}, nil, Sent{})
	noErr(t, err)
	start := x.at
	use := func(after time.Duration) *Session {
		t.Helper()
		x.at = x.at.Add(after)
		noErr(t, x.Prune(ctx, keep))
		sess, err := x.Session(ctx, id, idle, lifetime)
		if err != nil {
			t.Fatalf("at %v: %v", x.at.Sub(start), err)
		}
		return sess
	}
	if sess := use(30 * time.Second); !sess.SeenAt.Equal(start) {
		t.Errorf("renewed within a minute: %+v", sess)
	}
	// Unused for nearly two days, twice: each use starts them again.
	for range 2 {
		if sess := use(idle - time.Minute); !sess.SeenAt.Equal(x.at) || !sess.CreatedAt.Equal(start) {
			t.Errorf("not renewed: %+v", sess)
		}
	}
	// Used every day, it ends at its lifetime.
	for x.at.Add(24*time.Hour).Sub(start) <= lifetime {
		use(24 * time.Hour)
	}
	x.at = start.Add(lifetime + time.Second)
	if _, err := x.Session(ctx, id, idle, lifetime); !errors.Is(err, ErrNotFound) {
		t.Errorf("past its lifetime: %v", err)
	}

	// Unused for longer than two days, it ends, and Prune deletes it.
	id, err = x.CreateSession(ctx, Actor{Principal: "olive", Name: "Olive"}, nil, Sent{})
	noErr(t, err)
	x.at = x.at.Add(idle)
	noErr(t, x.Prune(ctx, keep))
	if _, err := x.Session(ctx, id, idle, lifetime); err != nil {
		t.Errorf("at the end of idle: %v", err)
	}
	x.at = x.at.Add(idle + time.Millisecond)
	noErr(t, x.Prune(ctx, keep))
	var n int
	noErr(t, x.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&n))
	if n != 0 {
		t.Errorf("%d sessions after Prune", n)
	}
}

// A session that ends while it is read, by signing out or Prune, is not
// live: its use must not set its cookie again.
func TestSessionEndedWhileRead(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	var s *Store
	var during func()
	s, err := Open(filepath.Join(t.TempDir(), "x.db"), func() time.Time {
		if f := during; f != nil {
			during = nil
			f()
		}
		return at
	})
	noErr(t, err)
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	id, err := s.CreateSession(ctx, Actor{Principal: "olive", Name: "Olive"}, nil, Sent{})
	noErr(t, err)
	at = at.Add(time.Hour)
	// Session reads the clock after it reads the row.
	during = func() { noErr(t, s.EndSession(ctx, id)) }
	if sess, err := s.Session(ctx, id, 48*time.Hour, 30*24*time.Hour); !errors.Is(err, ErrNotFound) {
		t.Errorf("%+v %v", sess, err)
	}
	if during != nil {
		t.Fatal("the session was not ended while it was read")
	}
}
