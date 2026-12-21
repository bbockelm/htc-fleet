package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"unicode/utf8"
)

// BoardName is how a person appears on the leaderboard of people.
type BoardName struct {
	// Name is the one they chose, and Shown whether others see it.
	Name  string
	Shown bool
	// Public says that the public leaderboard shows the name too. It is
	// set only with Shown.
	Public bool
	// Hidden says that staff took the person off the board.
	Hidden bool
}

// MaxBoardName is the most characters a name on the leaderboard has.
const MaxBoardName = 40

// BoardNameOK reports whether a person may appear as name: as a title, up to
// MaxBoardName characters.
func BoardNameOK(name string) bool {
	return TitleOK(name) && utf8.RuneCountInString(name) <= MaxBoardName
}

// BoardNames returns how people appear on the leaderboard, by principal. Who
// is not there chose nothing.
func (s *Store) BoardNames(ctx context.Context) (map[string]BoardName, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT principal, display_name, shown, public, hidden FROM leaderboard_names`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]BoardName{}
	for rows.Next() {
		var p string
		var n BoardName
		if err := rows.Scan(&p, &n.Name, &n.Shown, &n.Public, &n.Hidden); err != nil {
			return nil, err
		}
		out[p] = n
	}
	return out, rows.Err()
}

func boardName(ctx context.Context, t *sql.Tx, principal string) (n BoardName, err error) {
	err = t.QueryRowContext(ctx, `SELECT display_name, shown, public, hidden FROM leaderboard_names WHERE principal = ?`, principal).Scan(&n.Name, &n.Shown, &n.Public, &n.Hidden)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return n, err
}

func (s *Store) setBoardName(ctx context.Context, t *sql.Tx, principal string, n BoardName) error {
	_, err := t.ExecContext(ctx, `INSERT INTO leaderboard_names (principal, display_name, shown, public, hidden, updated_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT (principal) DO UPDATE SET display_name = excluded.display_name, shown = excluded.shown, public = excluded.public,
		hidden = excluded.hidden, updated_at = excluded.updated_at`, principal, n.Name, n.Shown, n.Public, n.Hidden, millis(s.now()))
	return err
}

// SetBoardName sets the name that a person chose for the leaderboard,
// whether others see it, and whether the public leaderboard shows it too.
// It returns ErrPublicUnshown for a name that is public but not shown.
func (s *Store) SetBoardName(ctx context.Context, a Actor, name string, shown, public bool) error {
	if public && !shown {
		return ErrPublicUnshown
	}
	return s.tx(ctx, func(t *sql.Tx) error {
		was, err := boardName(ctx, t, a.Principal)
		if err != nil || was.Name == name && was.Shown == shown && was.Public == public {
			return err
		}
		n := BoardName{Name: name, Shown: shown, Public: public, Hidden: was.Hidden}
		if err := s.setBoardName(ctx, t, a.Principal, n); err != nil {
			return err
		}
		text := "Appears without a name."
		switch {
		case public:
			text = fmt.Sprintf("Appears as %s, also on the public leaderboard.", quote(name))
		case shown:
			text = fmt.Sprintf("Appears as %s.", quote(name))
		}
		return s.audit(ctx, t, a, BoardNamed, "", text, Fields{"Name": name, "Shown": shown, "Public": public,
			"Previous": was.Name, "PreviouslyShown": was.Shown, "PreviouslyPublic": was.Public})
	})
}

// ErrPublicUnshown is the error of a name for the public leaderboard that
// others do not see.
var ErrPublicUnshown = errors.New("a name is on the public leaderboard only if it is shown")

// HideOnBoard takes a person off the leaderboard of people, or puts them back.
// It returns ErrNotFound if nobody with that principal signed in or has a
// machine.
func (s *Store) HideOnBoard(ctx context.Context, a Actor, principal string, hidden bool) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		was, err := boardName(ctx, t, principal)
		if err != nil || was.Hidden == hidden {
			return err
		}
		var known bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM people WHERE principal = ?1) OR EXISTS (SELECT 1 FROM hosts WHERE owner = ?1)
			OR EXISTS (SELECT 1 FROM activity_daily WHERE owner = ?1)`, principal).Scan(&known); err != nil || !known || principal == "" {
			return errors.Join(err, cond(!known || principal == "", ErrNotFound))
		}
		was.Hidden = hidden
		if err := s.setBoardName(ctx, t, principal, was); err != nil {
			return err
		}
		event, text := BoardShown, "Put %s back on the leaderboard."
		if hidden {
			event, text = BoardHidden, "Took %s off the leaderboard."
		}
		return s.audit(ctx, t, a, event, "", fmt.Sprintf(text, principal), Fields{"Person": principal})
	})
}
