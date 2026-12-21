package agent

import (
	"crypto/mldsa"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

// endorsement is one of the fleet's key, signed by by.
func (w *world) endorsement(by *mldsa.PrivateKey, pub *mldsa.PublicKey, change func(*release.Endorsement)) *release.Envelope {
	w.t.Helper()
	now := time.Now().UTC()
	en := &release.Endorsement{Format: release.EndorsementFormat, Key: release.FormatPublicKey(pub), Names: []string{"sample"},
		Issued: now.Add(-time.Minute), Expires: now.Add(30 * 24 * time.Hour), Note: "Example"}
	if change != nil {
		change(en)
	}
	e, err := release.SignEndorsement(en, by)
	if err != nil {
		w.t.Fatal(err)
	}
	return e
}

func revoke(en *release.Endorsement) {
	en.Names, en.Fleets, en.Expires, en.Revoked, en.Issued = nil, nil, time.Time{}, true, time.Now().UTC()
}

func signedBy(t *testing.T, r *release.Release, key *mldsa.PrivateKey) *release.Envelope {
	t.Helper()
	e, err := release.Sign(r, key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// refusedWith returns a condition: the service is told that the desired state
// of generation g is refused for a reason that contains why.
func (w *world) refusedWith(g, why string) func() bool {
	return func() bool {
		st := w.fleet.Status()
		return st != nil && strings.Contains(st.Refused, why) && w.agent.store.get().Desired.Generation == g
	}
}

// A release signed by a key of the fleet's runs once the machine has its
// endorsement by a key of its own, and keeps running after a restart without
// it. A revocation stops it, and the endorsement cannot be sent again.
func TestEndorsedKey(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		fleetKey, err := release.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		fleetPub := fleetKey.PublicKey()
		v2 := signedBy(t, sample("2"), fleetKey)

		g := w.fleet.Want(api.Desired{Release: v2})
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "not signed by a trusted key (key "+release.KeyID(fleetPub)+")"))
		if !w.runs("ep", "1") {
			t.Error("a refused release stopped what ran")
		}

		endorsed := w.endorsement(w.signer, fleetPub, nil)
		g = w.fleet.Want(api.Desired{Release: v2, Endorsements: []*release.Envelope{endorsed}})
		w.until("version 2", 2*time.Hour, func() bool { return w.runs("ep", "2") && w.settled(g) })
		keys := w.agent.overview().ReleaseKeys
		if len(keys) != 2 || keys[0].ID != release.KeyID(w.signer.PublicKey()) || keys[0].Signs != "any release" ||
			keys[1].ID != release.KeyID(fleetPub) || keys[1].EndorsedBy != keys[0].ID || keys[1].Problem != "" ||
			!strings.HasPrefix(keys[1].Signs, "releases named sample until ") || keys[1].Note != "Example" {
			t.Errorf("release keys %+v", keys)
		}

		// Kept: after a restart the service need not send it again.
		w.kill()
		w.start(0)
		with2 := sample("2")
		two := "2"
		with2.Variables["cores"] = release.Variable{Type: "int", Default: &two}
		g = w.fleet.Want(api.Desired{Release: signedBy(t, with2, fleetKey)})
		w.until("the change without the endorsement", time.Hour, func() bool { return w.settled(g) })

		// Withdrawn: nothing that the key signed runs, not even what ran
		// well before.
		revoked := w.endorsement(w.signer, fleetPub, revoke)
		g = w.fleet.Want(api.Desired{Release: v2, Endorsements: []*release.Envelope{revoked}})
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "the endorsement of key "+release.KeyID(fleetPub)+" was withdrawn"))
		w.until("stopped", time.Hour, func() bool { return w.docker.running("ep") == nil })
		if keys := w.agent.overview().ReleaseKeys; len(keys) != 2 || !strings.HasPrefix(keys[1].Problem, "was withdrawn on") {
			t.Errorf("release keys %+v", keys)
		}

		// The endorsement again changes nothing.
		g = w.fleet.Want(api.Desired{Release: v2, Values: map[string]string{"cores": "3"}, Endorsements: []*release.Envelope{endorsed}})
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "was withdrawn"))

		// A release of the machine's own key runs as before.
		g = w.want(sample("1"))
		w.until("version 1", 2*time.Hour, func() bool { return w.runs("ep", "1") && w.settled(g) })
	})
}

// What the machine refuses to take from the service: an endorsement that no
// key of its own signed, such as one the service made; one for other names or
// other fleets; one that has expired.
func TestEndorsementRefusals(t *testing.T) {
	stranger, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		by     func(w *world) *mldsa.PrivateKey
		change func(*release.Endorsement)
		wait   time.Duration
		why    string
	}{
		"signed by the service": {func(*world) *mldsa.PrivateKey { return stranger }, nil, 0, "not signed by a trusted key"},
		"other names": {nil, func(en *release.Endorsement) { en.Names = []string{"other-*"} }, 0,
			"may sign only releases named other-*"},
		"other fleet": {nil, func(en *release.Endorsement) { en.Fleets = []string{"https://elsewhere.test"} }, 0,
			"is for other fleets"},
		"expired": {nil, func(en *release.Endorsement) { en.Expires = en.Issued.Add(2 * time.Hour) }, 3 * time.Hour, "expired on"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				running(w)
				fleetKey, err := release.GenerateKey()
				if err != nil {
					t.Fatal(err)
				}
				by := w.signer
				if c.by != nil {
					by = c.by(w)
				}
				e := w.endorsement(by, fleetKey.PublicKey(), c.change)
				g := w.fleet.Want(api.Desired{Release: signedBy(t, sample("2"), fleetKey), Endorsements: []*release.Envelope{e}})
				if c.wait > 0 {
					w.until("version 2", 2*time.Hour, func() bool { return w.runs("ep", "2") && w.settled(g) })
					time.Sleep(c.wait)
				}
				w.until("a refusal", 10*time.Minute, w.refusedWith(g, c.why))
				if c.wait == 0 && !w.runs("ep", "1") {
					t.Error("a refused release stopped what ran")
				}
				data, err := os.ReadFile(filepath.Join(w.cfg.stateDir, endorsementsFile))
				kept := err == nil && strings.Contains(string(data), e.KeyID)
				if kept != (c.by == nil) {
					t.Errorf("kept %t: %v", kept, err)
				}
			})
		})
	}
}

// What is kept is checked against FLEET_RELEASE_KEYS at every start: an
// endorsement by a key that the machine no longer trusts is dropped.
func TestKeptEndorsementsReadAgain(t *testing.T) {
	dir := t.TempDir()
	root, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	fleetKey, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Service: "https://fleet.test", stateDir: dir, keys: []*mldsa.PublicKey{root.PublicKey()}}
	w := &world{t: t, signer: root}
	discard := func() *slog.Logger { return slog.New(slog.DiscardHandler) }
	k := openKeyring(cfg, discard())
	changed, err := k.take([]*release.Envelope{w.endorsement(root, fleetKey.PublicKey(), nil), w.endorsement(other, fleetKey.PublicKey(), nil)}, time.Now())
	if len(changed) != 1 || err == nil {
		t.Fatalf("took %d: %v", len(changed), err)
	}
	if again, err := k.take([]*release.Envelope{changed[0].Envelope}, time.Now()); len(again) != 0 || err != nil {
		t.Errorf("took it twice: %d, %v", len(again), err)
	}
	r := signedBy(t, sample("1"), fleetKey)
	if _, err := openKeyring(cfg, discard()).at(time.Now()).Open(r); err != nil {
		t.Errorf("after a restart: %v", err)
	}
	cfg.keys = []*mldsa.PublicKey{other.PublicKey()}
	if _, err := openKeyring(cfg, discard()).at(time.Now()).Open(r); err == nil {
		t.Error("kept an endorsement by a key that is no longer trusted")
	}
}
