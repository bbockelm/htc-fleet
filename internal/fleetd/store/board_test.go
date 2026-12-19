package store

import (
	"database/sql"
	"errors"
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
		if err := x.SetBoardName(t.Context(), olive, "Ollie", true); err != nil {
			t.Fatal(err)
		}
	}
	want("named", BoardName{Name: "Ollie", Shown: true})
	if err := x.HideOnBoard(t.Context(), stan, "olive", true); err != nil {
		t.Fatal(err)
	}
	want("hidden", BoardName{Name: "Ollie", Shown: true, Hidden: true})
	// The person's own choice does not bring them back.
	if err := x.SetBoardName(t.Context(), olive, "Ollie", false); err != nil {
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
	}{{BoardNamed, 2}, {BoardHidden, 1}, {BoardShown, 1}} {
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
