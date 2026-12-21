package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBoardNames(t *testing.T) {
	x := openTimed(t)
	olive := x.signedIn(Actor{Principal: "olive", Name: "Olive"})
	stan := Actor{Principal: "stan", Name: "Stan"}
	want := func(name string, n BoardName) {
		t.Helper()
		got, err := x.BoardNames(t.Context())
		if err != nil || got["olive"] != n {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, n)
		}
	}
	want("at first", BoardName{})
	for range 2 { // the second changes nothing
		if err := x.SetBoardName(t.Context(), olive, "Ollie", true, false); err != nil {
			t.Fatal(err)
		}
	}
	want("named", BoardName{Name: "Ollie", Shown: true})
	// The public leaderboard shows only a name that others see.
	if err := x.SetBoardName(t.Context(), olive, "Ollie", false, true); !errors.Is(err, ErrPublicUnshown) {
		t.Errorf("public, not shown: %v", err)
	}
	want("still named", BoardName{Name: "Ollie", Shown: true})
	if err := x.SetBoardName(t.Context(), olive, "Ollie", true, true); err != nil {
		t.Fatal(err)
	}
	want("public", BoardName{Name: "Ollie", Shown: true, Public: true})
	if log := x.audited(BoardNamed); len(log) == 0 || log[0].Detail != `Appears as "Ollie", also on the public leaderboard.` ||
		!strings.Contains(string(log[0].Fields), `"Public":true`) || !strings.Contains(string(log[0].Fields), `"PreviouslyPublic":false`) {
		t.Errorf("the audit log: %+v", log)
	}
	if err := x.SetBoardName(t.Context(), olive, "Ollie", true, false); err != nil {
		t.Fatal(err)
	}
	want("not public", BoardName{Name: "Ollie", Shown: true})
	if err := x.HideOnBoard(t.Context(), stan, "olive", true); err != nil {
		t.Fatal(err)
	}
	want("hidden", BoardName{Name: "Ollie", Shown: true, Hidden: true})
	// The person's own choice does not bring them back.
	if err := x.SetBoardName(t.Context(), olive, "Ollie", false, false); err != nil {
		t.Fatal(err)
	}
	want("still hidden", BoardName{Name: "Ollie", Hidden: true})
	if err := x.HideOnBoard(t.Context(), stan, "olive", false); err != nil {
		t.Fatal(err)
	}
	want("back", BoardName{Name: "Ollie"})
	if err := x.HideOnBoard(t.Context(), stan, "nobody", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("nobody: %v", err)
	}
	for _, c := range []struct {
		event Event
		n     int
	}{{BoardNamed, 4}, {BoardHidden, 1}, {BoardShown, 1}} {
		if got := x.audited(c.event); len(got) != c.n {
			t.Errorf("%s: %d entries, want %d", c.event.Name, len(got), c.n)
		}
	}
	// Who is forgotten leaves no name.
	x.at = x.at.Add(1000 * 24 * time.Hour)
	if err := x.tx(t.Context(), func(tx *sql.Tx) error {
		_, err := forgetPeople(t.Context(), tx, x.at)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := x.BoardNames(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("forgotten: %+v, %v", got, err)
	}
}

func TestBoardNameOK(t *testing.T) {
	for name, want := range map[string]bool{
		"Olive": true, strings.Repeat("ö", MaxBoardName): true, strings.Repeat("o", MaxBoardName+1): false, "": false, "a\nb": false,
	} {
		if got := BoardNameOK(name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
}

// A database of an earlier version gains the public choice, off for everyone.
func TestBoardNamesPublicAdded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "old.db")
	db, err := connect(p, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE leaderboard_names (principal TEXT PRIMARY KEY, display_name TEXT NOT NULL,
		shown INTEGER NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL);
		INSERT INTO leaderboard_names VALUES ('olive', 'Ollie', 1, 0, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 { // and again, once it is there
		s, err := Open(p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.BoardNames(t.Context()); err != nil || got["olive"] != (BoardName{Name: "Ollie", Shown: true}) {
			t.Errorf("%+v %v", got, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
