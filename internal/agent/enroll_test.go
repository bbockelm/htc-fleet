package agent

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleettest"
)

// newcomer is a host whose key the service does not know.
func newcomer(t *testing.T, f func(*testing.T, *world)) {
	t.Helper()
	inWorld(t, func(t *testing.T, w *world) {
		w.fleet = fleettest.New("https://fleet.test")
		f(t, w)
	})
}

func TestEnroll(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		time.Sleep(time.Hour)
		if w.agent.store.get().HostID != "" {
			t.Fatal("enrolled without anybody's consent")
		}
		var events []EnrollEvent
		w.agent.enroll(t.Context(), func(ev EnrollEvent) {
			events = append(events, ev)
			if ev.Code != nil {
				if !strings.HasSuffix(ev.Code.VerificationURIComplete, ev.Code.UserCode) {
					t.Errorf("code %+v", ev.Code)
				}
				time.AfterFunc(time.Minute, func() { _ = w.fleet.Decide(ev.Code.UserCode, true) })
			}
		})
		if len(events) != 2 || !events[1].Done {
			t.Fatalf("events %+v", events)
		}
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.kill()
		w.start(0)
		w.until("still enrolled", time.Minute, func() bool { return w.fleet.Status() != nil })
	})
}

func TestEnrollExpires(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		codes := 0
		var last EnrollEvent
		w.agent.enroll(t.Context(), func(ev EnrollEvent) {
			last = ev
			if ev.Code == nil {
				return
			}
			if codes++; codes == 3 {
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			}
		})
		if codes != 3 || !last.Done {
			t.Errorf("%d codes, %+v", codes, last)
		}
	})
}

func TestEnrollDenied(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		var last EnrollEvent
		w.agent.enroll(t.Context(), func(ev EnrollEvent) {
			last = ev
			if ev.Code != nil {
				_ = w.fleet.Decide(ev.Code.UserCode, false)
			}
		})
		if last.Fail != "the request was turned down" {
			t.Errorf("%+v", last)
		}
	})
}

// The service asks for more time between polls than it said at first.
func TestEnrollSlowDown(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		f := w.start
		f(0)
		w.fleet.Interval = 1
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.agent.enroll(t.Context(), func(ev EnrollEvent) {
				if ev.Code != nil {
					w.fleet.Slow(ev.Code.UserCode, 8*time.Second)
					time.AfterFunc(time.Minute, func() { _ = w.fleet.Decide(ev.Code.UserCode, true) })
				}
				if ev.Fail != "" {
					t.Error(ev.Fail)
				}
			})
		}()
		<-done
		if n := w.fleet.SlowDowns(); n < 1 || n > 3 {
			t.Errorf("told %d times to slow down", n)
		}
	})
}

func TestEnrollThroughAnOutage(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		w.setOffline(true)
		time.AfterFunc(10*time.Minute, func() { w.setOffline(false) })
		var events []EnrollEvent
		w.agent.enroll(t.Context(), func(ev EnrollEvent) {
			events = append(events, ev)
			if ev.Code != nil {
				_ = w.fleet.Decide(ev.Code.UserCode, true)
				w.setOffline(true)
				time.AfterFunc(2*time.Minute, func() { w.setOffline(false) })
			}
		})
		if !strings.Contains(events[0].Note, "no route to host") || !events[len(events)-1].Done {
			t.Errorf("%+v", events)
		}
	})
}

func TestEnrollGivenUp(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		ctx, cancel := context.WithCancel(t.Context())
		var events []EnrollEvent
		w.agent.enroll(ctx, func(ev EnrollEvent) {
			events = append(events, ev)
			cancel()
		})
		if len(events) != 1 {
			t.Errorf("%+v", events)
		}
	})
}

// A key that an administrator registered is enough.
func TestRegisteredBeforehand(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		pub, thumbprint, err := PublicKey(w.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if thumbprint != api.KeyThumbprint(pub) {
			t.Error("wrong thumbprint")
		}
		w.want(sample("1"))
		w.start(0)
		time.Sleep(time.Hour)
		w.fleet.Register(ed25519.PublicKey(pub))
		w.until("version 1", 15*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

func TestClockSkew(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		pub, _, err := PublicKey(w.cfg)
		if err != nil {
			t.Fatal(err)
		}
		w.fleet.Register(ed25519.PublicKey(pub))
		w.start(0)
		synctest.Wait()
		f := w.agent.fleet
		f.mu.Lock()
		f.skew, f.token = time.Hour, "" // as if our clock were an hour slow
		f.mu.Unlock()
		if err := f.signIn(t.Context()); errorCode(err) != "invalid_client" {
			t.Errorf("got %v", err)
		}
		// The refusal carried the right time.
		if err := f.signIn(t.Context()); err != nil {
			t.Error(err)
		}
		w.fleet.Forgive()
	})
}

func TestHostKey(t *testing.T) {
	dir := t.TempDir()
	key, err := loadHostKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, err := loadHostKey(dir)
	if err != nil || !key.Equal(again) {
		t.Errorf("another key the second time: %v", err)
	}
	path := filepath.Join(dir, "host.key")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info.Mode(), err)
	}
	if files, _ := os.ReadDir(dir); len(files) != 1 {
		t.Errorf("left %v", files)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHostKey(dir); err == nil {
		t.Error("took a key that others can read")
	}
}

func TestOneAgentAtATime(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		if _, _, err := New(w.cfg, Options{Docker: w.session}); !errors.Is(err, ErrRunning) {
			t.Errorf("got %v", err)
		}
	})
}
