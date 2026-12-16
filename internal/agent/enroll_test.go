package agent

import (
	"context"
	"crypto"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"authelia.com/provider/jose"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleettest"
	"github.com/bbockelm/htc-zygote/release"
)

// newcomer is a host whose key the service does not know.
func newcomer(t *testing.T, f func(*testing.T, *world)) {
	t.Helper()
	inWorld(t, func(t *testing.T, w *world) {
		w.fleet = fleettest.New("https://fleet.test")
		f(t, w)
	})
}

// enroll gives up after a few hours, so that a fault ends the test.
func (w *world) enroll(show func(EnrollEvent)) {
	ctx, cancel := context.WithTimeout(w.t.Context(), 3*time.Hour)
	defer cancel()
	w.agent.enroll(ctx, show)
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
		w.enroll(func(ev EnrollEvent) {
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

// hostFleet is the client side of a new host.
func (w *world) hostFleet() *fleet {
	w.t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		w.t.Fatal(err)
	}
	return newFleet("https://fleet.test", w, key, &secrets{}, func() bool { return false })
}

// Only the key that is registered gets in, with an assertion made for the
// service and used once.
func TestAssertion(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		mine, other := w.hostFleet(), w.hostFleet()
		other.base = "https://elsewhere.test"
		w.fleet.Register(mine.key.PublicKey())
		if err := mine.signIn(t.Context()); err != nil {
			t.Fatal(err)
		}
		proof := func(f *fleet) string {
			t.Helper()
			a, err := f.assertion()
			if err != nil {
				t.Fatal(err)
			}
			return a
		}
		used := proof(mine)
		forged := newFleet(mine.base, w, other.key, &secrets{}, nil)
		mixed := strings.Join(append(strings.Split(proof(mine), ".")[:2], strings.Split(proof(forged), ".")[2]), ".")
		elsewhere := newFleet(other.base, w, mine.key, &secrets{}, nil)
		for _, c := range []struct {
			name, assertion string
			status          int
		}{
			{"good", used, http.StatusOK},
			{"used before", used, http.StatusUnauthorized},
			{"for another service", proof(elsewhere), http.StatusUnauthorized},
			{"signed by another key", mixed, http.StatusUnauthorized},
			{"of an unknown key", proof(forged), http.StatusUnauthorized},
		} {
			meta, err := mine.discover(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			form := url.Values{
				"grant_type": {api.GrantClientCredentials}, "scope": {api.ScopeHost},
				"client_assertion_type": {api.AssertionType}, "client_assertion": {c.assertion},
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, meta.Token, strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			w.fleet.ServeHTTP(rec, r)
			if rec.Code != c.status {
				t.Errorf("%s: status %d: %s", c.name, rec.Code, rec.Body)
			}
		}
		w.fleet.Forgive()
	})
}

// The library computes the same name for a key as the service's interface does.
func TestThumbprint(t *testing.T) {
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	jwk := jose.JSONWebKey{Key: key.PublicKey(), Algorithm: api.AssertionAlg}
	sum, err := jwk.Thumbprint(crypto.SHA256)
	if err != nil || base64.RawURLEncoding.EncodeToString(sum) != api.KeyThumbprint(key.PublicKey()) {
		t.Errorf("%x, %v", sum, err)
	}
}

func TestMetadata(t *testing.T) {
	for _, c := range []struct {
		name, member, value, want string
	}{
		{"as it should be", "issuer", "https://fleet.test", ""},
		{"another issuer", "issuer", "https://elsewhere.test", "says that it is"},
		{"a slash too many", "issuer", "https://fleet.test/", "says that it is"},
		{"token endpoint elsewhere", "token_endpoint", "https://elsewhere.test/token", "token_endpoint"},
		{"token endpoint on another port", "token_endpoint", "https://fleet.test:8443/token", "token_endpoint"},
		{"token endpoint in the clear", "token_endpoint", "http://fleet.test/token", "token_endpoint"},
		{"no token endpoint", "token_endpoint", "", "token_endpoint"},
		{"registration elsewhere", "registration_endpoint", "https://fleet.test.elsewhere.test/", "registration_endpoint"},
		{"device authorization elsewhere", "device_authorization_endpoint", "https://fleet.test@elsewhere.test/", "device_authorization_endpoint"},
		{"no registration", "registration_endpoint", "", "does not let machines ask"},
	} {
		t.Run(c.name, func(t *testing.T) {
			newcomer(t, func(t *testing.T, w *world) {
				w.fleet.AlterMetadata(func(m map[string]any) { m[c.member] = c.value })
				var last EnrollEvent
				w.start(0)
				w.enroll(func(ev EnrollEvent) {
					last = ev
					if ev.Code != nil {
						_ = w.fleet.Decide(ev.Code.UserCode, true)
					}
				})
				if c.want == "" && !last.Done || c.want != "" && !strings.Contains(last.Fail, c.want) {
					t.Errorf("%+v", last)
				}
				if n := w.fleet.Requests("device"); c.want != "" && n != 0 {
					t.Errorf("went on anyway")
				}
			})
		})
	}
}

// A host registers when the service does not know it, and only then.
func TestRegistersOnce(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		time.Sleep(time.Hour)
		if n := w.fleet.Requests("register"); n != 0 {
			t.Errorf("registered %d times before its owner asked", n)
		}
		for range 2 {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			w.agent.enroll(ctx, func(EnrollEvent) {})
			cancel()
		}
		w.enroll(func(ev EnrollEvent) {
			if ev.Code != nil {
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			}
		})
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.kill()
		w.start(0)
		time.Sleep(time.Hour)
		if n := w.fleet.Requests("register"); n != 1 {
			t.Errorf("registered %d times", n)
		}
	})
}

// The service loses its clients. Nothing stops for that, and the host makes
// itself known again without asking all the time.
func TestServiceForgets(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.docker.mu.Lock()
		before := len(w.docker.log)
		w.docker.mu.Unlock()

		w.fleet.LoseHosts(false)
		g := w.want(sample("1"))
		w.until("the next instructions", 15*time.Minute, func() bool { return w.settled(g) })
		if n := w.fleet.Requests("register"); n != 1 {
			t.Errorf("registered %d times", n)
		}

		// Now it does not remember that anybody authorized this host either.
		w.fleet.LoseHosts(true)
		time.Sleep(2 * time.Minute) // no request from before is left
		w.docker.say("ep", "in between")
		w.fleet.Want(api.Desired{})
		time.Sleep(6 * time.Hour)
		if o := w.agent.overview(); !o.Enrolled || !strings.Contains(o.ServiceProblem, "htc-zygote enroll") {
			t.Errorf("%+v", o)
		}
		w.docker.mu.Lock()
		if !w.runs("ep", "1") || len(w.docker.log) != before {
			t.Errorf("something was changed: %s", strings.Join(w.docker.log[before:], "; "))
		}
		w.docker.mu.Unlock()

		w.enroll(func(ev EnrollEvent) {
			if ev.Code != nil {
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			}
		})
		w.until("what it wants now", 5*time.Minute, func() bool { return !w.runs("ep", "1") })
		w.until("the log", 5*time.Minute, func() bool { return slices.Contains(w.sentLogs("ep"), "in between") })
	})
}

// The service moves its endpoints, which its metadata tells.
func TestServiceMoves(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.start(0)
		time.Sleep(time.Minute)
		w.fleet.Move("/oauth2")
		time.Sleep(2 * time.Minute) // no request from before is left
		w.want(sample("1"))
		w.until("version 1", 15*time.Minute, func() bool { return w.runs("ep", "1") })
		w.fleet.Forgive() // the request to where the endpoint was
	})
}

// A service that never remembers a key is not asked to over and over.
func TestRegisterBacksOff(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.fleet.Amnesia()
		time.Sleep(12 * time.Hour)
		if n := w.fleet.Requests("register"); n < 12 || n > 40 {
			t.Errorf("registered %d times in 12 hours", n)
		}
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if !w.runs("ep", "1") {
			t.Error("stopped for it")
		}
	})
}

func TestEnrollExpires(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		codes := 0
		var last EnrollEvent
		w.enroll(func(ev EnrollEvent) {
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
		w.enroll(func(ev EnrollEvent) {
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

// A poll that comes too early makes both sides add five seconds.
func TestEnrollSlowDown(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		var last EnrollEvent
		w.enroll(func(ev EnrollEvent) {
			last = ev
			if ev.Code == nil {
				return
			}
			time.AfterFunc(12*time.Second, func() {
				if err := w.fleet.Polled(ev.Code.UserCode); err != nil {
					t.Error(err)
				}
			})
			time.AfterFunc(time.Minute, func() { _ = w.fleet.Decide(ev.Code.UserCode, true) })
		})
		if !last.Done {
			t.Errorf("%+v", last)
		}
		if n := w.fleet.SlowDowns(); n != 1 {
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
		w.enroll(func(ev EnrollEvent) {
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

// The service loses the request while somebody is about to approve it.
func TestEnrollForgotten(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		codes := 0
		var last EnrollEvent
		w.enroll(func(ev EnrollEvent) {
			last = ev
			if ev.Code == nil {
				return
			}
			if codes++; codes == 1 {
				w.fleet.LoseHosts(true)
			} else if err := w.fleet.Decide(ev.Code.UserCode, true); err != nil {
				t.Error(err)
			}
		})
		if codes != 2 || !last.Done {
			t.Errorf("%d codes, %+v", codes, last)
		}
		if n := w.fleet.Requests("register"); n != 2 {
			t.Errorf("registered %d times", n)
		}
	})
}

func TestEnrollRevoked(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.fleet.Revoke(true)
		w.start(0)
		var events []EnrollEvent
		w.enroll(func(ev EnrollEvent) { events = append(events, ev) })
		if len(events) != 1 || !strings.Contains(events[0].Fail, "removed this machine") || w.fleet.Requests("device") != 0 {
			t.Errorf("%+v", events)
		}
	})
}

// Tokens are renewed before they expire, by one request however many need it.
func TestTokenRenewal(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		time.Sleep(10 * time.Hour)
		// A token is good for ten minutes, and used for eight; a request may wait for one.
		if n := w.fleet.Requests("token"); n < 60 || n > 75 {
			t.Errorf("%d tokens in ten hours", n)
		}
		f := w.agent.fleet
		f.signOut()
		before := w.fleet.Requests("token")
		done := make(chan error)
		for range 5 {
			go func() { done <- f.signIn(t.Context()) }()
		}
		for range 5 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		if n := w.fleet.Requests("token") - before; n != 1 {
			t.Errorf("%d requests for one token", n)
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
		pub, err := PublicKey(w.cfg)
		if err != nil {
			t.Fatal(err)
		}
		w.want(sample("1"))
		w.start(0)
		time.Sleep(time.Hour)
		w.fleet.Register(pub)
		w.until("version 1", 15*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

func TestClockSkew(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		pub, err := PublicKey(w.cfg)
		if err != nil {
			t.Fatal(err)
		}
		w.fleet.Register(pub)
		w.start(0)
		synctest.Wait()
		f := w.agent.fleet
		for _, skew := range []time.Duration{time.Hour, -time.Hour} {
			f.mu.Lock()
			f.skew, f.token = skew, "" // as if our clock were wrong
			f.mu.Unlock()
			if err := f.signIn(t.Context()); err != nil {
				t.Error(err)
			}
		}
		if n := len(w.fleet.Problems()); n != 2 {
			t.Errorf("%d refusals", n)
		}
		if n := w.fleet.Requests("register"); n != 0 {
			t.Errorf("registered %d times", n)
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
	if err := os.Chmod(path, 0o640); err != nil { //nolint:gosec // too open, to be refused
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
