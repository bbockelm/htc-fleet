package store

import (
	"errors"
	"testing"
	"time"
)

func TestGrants(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	if err := x.GrantEnroll(ctx, stan, "i,nobody", time.Time{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("somebody who never signed in: %v", err)
	}
	_, err := x.CreateSession(ctx, Actor{Principal: "i,otto", Name: "Otto"}, nil, Sent{})
	noErr(t, err)
	if _, err := x.GrantOf(ctx, "i,otto"); !errors.Is(err, ErrNotFound) {
		t.Errorf("before: %v", err)
	}

	until := x.at.Add(time.Hour)
	noErr(t, x.GrantEnroll(ctx, stan, "i,otto", until))
	g, err := x.GrantOf(ctx, "i,otto")
	if err != nil || g.By != stan || !g.CreatedAt.Equal(x.at) || !g.ExpiresAt.Equal(until) || !g.Live(x.at) {
		t.Errorf("%+v %v", g, err)
	}
	created := x.audited(EnrollGranted)
	if len(created) != 1 || created[0].Actor.Principal != "i,stan" || fields(t, created[0])["Person"] != "i,otto" ||
		fields(t, created[0])["Expires"] != "2030-01-01T01:00:00Z" {
		t.Errorf("%+v", created)
	}

	// It ends by itself, is listed for a while, and then is gone.
	x.at = until
	if _, err := x.GrantOf(ctx, "i,otto"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired: %v", err)
	}
	keep := Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: time.Hour, Trail: time.Hour, People: 1000 * time.Hour}
	noErr(t, x.Prune(ctx, keep))
	if all, err := x.Grants(ctx); err != nil || len(all) != 1 {
		t.Errorf("%+v %v", all, err)
	}
	x.at = x.at.Add(keepGrants + time.Minute)
	noErr(t, x.Prune(ctx, keep))
	if all, err := x.Grants(ctx); err != nil || len(all) != 0 {
		t.Errorf("%+v %v", all, err)
	}
}

// A grant for good outlasts pruning; a new end is a change, and the
// log keeps the one before.
func TestGrantForGood(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	_, err := x.CreateSession(ctx, Actor{Principal: "i,otto", Name: "Otto"}, nil, Sent{})
	noErr(t, err)
	keep := Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour}
	noErr(t, x.GrantEnroll(ctx, stan, "i,otto", time.Time{}))
	if g, err := x.GrantOf(ctx, "i,otto"); err != nil || !g.ExpiresAt.IsZero() {
		t.Errorf("%+v %v", g, err)
	}
	if c := x.audited(EnrollGranted); len(c) != 1 || fields(t, c[0])["Expires"] != "never" {
		t.Errorf("%+v", c)
	}
	x.at = x.at.Add(10 * 365 * 24 * time.Hour)
	noErr(t, x.Prune(ctx, keep))
	if g, err := x.GrantOf(ctx, "i,otto"); err != nil || !g.ExpiresAt.IsZero() {
		t.Errorf("pruned for good: %+v %v", g, err)
	}

	// Given again, it changes, and the log keeps when it would have ended.
	until := x.at.Add(time.Hour)
	noErr(t, x.GrantEnroll(ctx, stan, "i,otto", until))
	noErr(t, x.GrantEnroll(ctx, stan, "i,otto", until.Add(time.Hour)))
	changed := x.audited(EnrollGrantChanged)
	if len(changed) != 2 || fields(t, changed[1])["Previous"] != "never" || fields(t, changed[1])["Expires"] != until.UTC().Format(time.RFC3339) ||
		fields(t, changed[0])["Previous"] != until.UTC().Format(time.RFC3339) {
		t.Errorf("%+v", changed)
	}
	if c := x.audited(EnrollGranted); len(c) != 1 {
		t.Errorf("a change counted as a grant: %+v", c)
	}
	noErr(t, x.WithdrawGrant(ctx, stan, "i,otto"))
	if _, err := x.GrantOf(ctx, "i,otto"); !errors.Is(err, ErrNotFound) {
		t.Errorf("withdrawn: %v", err)
	}
	if err := x.WithdrawGrant(ctx, stan, "i,otto"); !errors.Is(err, ErrNotFound) {
		t.Errorf("twice: %v", err)
	}
	if w := x.audited(EnrollGrantWithdrawn); len(w) != 1 || fields(t, w[0])["Person"] != "i,otto" || fields(t, w[0])["Name"] != "Otto" {
		t.Errorf("%+v", w)
	}
}
