package agent

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/bbockelm/htc-zygote/api"
)

// heldToken is the pool token and when it came.
type heldToken struct {
	api.PoolToken
	Obtained time.Time `json:"obtained"`
}

// tokenKeeper keeps the pool token fresh. It is on disk so that components can
// start after a reboot while the service is out of reach.
type tokenKeeper struct {
	path    string
	current *heldToken
	none    bool // the service issues none
	err     string
	retry   backoff
	next    time.Time
}

func openTokens(dir string) tokenKeeper {
	t := tokenKeeper{path: filepath.Join(dir, "pool-token.json")}
	var held heldToken
	if readJSON(t.path, &held) == nil && held.Token != "" {
		t.current = &held
	}
	return t
}

func (t *tokenKeeper) valid() bool {
	return t.current != nil && time.Now().Before(t.current.Expires)
}

// ready reports whether components that want a token can start.
func (t *tokenKeeper) ready() bool { return t.valid() || t.none }

func (t *tokenKeeper) problem() string {
	if t.err != "" {
		return "no pool token yet: " + t.err
	}
	return "waiting for a pool token"
}

// due returns when to ask next: at half of the token's life, or for a machine
// that gets none, now and then in case that changes.
func (t *tokenKeeper) due() time.Time {
	var at time.Time
	if t.valid() {
		at = t.current.Obtained.Add(t.current.Expires.Sub(t.current.Obtained) / 2)
	}
	if t.next.After(at) {
		return t.next
	}
	return at
}

func (t *tokenKeeper) forget() error {
	t.current, t.none, t.err, t.next = nil, false, "", time.Time{}
	if err := os.Remove(t.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (e *engine) keepToken(ctx context.Context, d *decision, v *view) {
	t := &e.tokens
	wanted := d.active && (d.goal.plan != nil && d.goal.plan.token || d.want != nil && d.want.token)
	if !wanted || e.busy["token"] != nil {
		return
	}
	if wait := time.Until(t.due()); wait > 0 {
		v.again(wait)
		return
	}
	var got *api.PoolToken
	e.start(ctx, "token", "token", time.Minute, func(ctx context.Context) (err error) {
		got, err = e.fleet.poolToken(ctx)
		return err
	}, func(err error) {
		switch {
		case err != nil:
			t.err = err.Error()
			t.next = time.Now().Add(t.retry.next())
			e.log.Warn("could not get a pool token", "error", err)
			return
		case got == nil:
			t.none = true
			t.next = time.Now().Add(time.Hour)
		default:
			t.none = false
			t.current = &heldToken{PoolToken: *got, Obtained: time.Now()}
			t.next = time.Now().Add(time.Minute)
			e.log.Info("new pool token", "expires", got.Expires)
			e.trail.token(got)
			if err := writeJSON(t.path, t.current); err != nil {
				e.log.Error("could not save the pool token", "error", err)
			}
		}
		t.err, t.retry = "", backoff{}
	})
}
