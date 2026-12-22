package agent

import (
	"crypto/mldsa"
	"encoding/json"
	"log/slog"
	"maps"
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

// Endorsements kept from before are read again even if the clock has gone
// back to before they were issued.
func TestKeptEndorsementsAfterTheClockWentBack(t *testing.T) {
	dir := t.TempDir()
	root, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	endorsedKey, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	revokedKey, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Service: "https://fleet.test", stateDir: dir, keys: []*mldsa.PublicKey{root.PublicKey()}}
	w := &world{t: t, signer: root}
	discard := slog.New(slog.DiscardHandler)
	later := time.Now().Add(5 * 24 * time.Hour).UTC()
	at := func(en *release.Endorsement) { en.Issued, en.Expires = later, later.Add(30*24*time.Hour) }
	revokeLater := func(en *release.Endorsement) { revoke(en); en.Issued = later }
	k := openKeyring(cfg, discard)
	sent := []*release.Envelope{w.endorsement(root, endorsedKey.PublicKey(), at), w.endorsement(root, revokedKey.PublicKey(), nil)}
	if changed, err := k.take(sent, later); len(changed) != 2 || err != nil {
		t.Fatalf("took %d: %v", len(changed), err)
	}
	// A revocation is taken whenever it was issued.
	if changed, err := k.take([]*release.Envelope{w.endorsement(root, revokedKey.PublicKey(), revokeLater)}, time.Now()); len(changed) != 1 || err != nil {
		t.Fatalf("took %d: %v", len(changed), err)
	}
	trust := openKeyring(cfg, discard).at(later.Add(time.Hour))
	if _, err := trust.Open(signedBy(t, sample("1"), endorsedKey)); err != nil {
		t.Errorf("after a restart with the clock back: %v", err)
	}
	if _, err := trust.Open(signedBy(t, sample("1"), revokedKey)); err == nil || !strings.Contains(err.Error(), "was withdrawn") {
		t.Errorf("revoked: %v", err)
	}
}

// Of more endorsements than it reads at once, the machine reads the
// revocations first, and says that it dropped the rest.
func TestManyEndorsements(t *testing.T) {
	root, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	fleetKey, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Service: "https://fleet.test", stateDir: t.TempDir(), keys: []*mldsa.PublicKey{root.PublicKey()}}
	w := &world{t: t, signer: root}
	var logged strings.Builder
	k := openKeyring(cfg, slog.New(slog.NewTextHandler(&logged, nil)))
	if changed, err := k.take([]*release.Envelope{w.endorsement(root, fleetKey.PublicKey(), nil)}, time.Now()); len(changed) != 1 || err != nil {
		t.Fatalf("took %d: %v", len(changed), err)
	}
	var sent []*release.Envelope
	for i := range maxEndorsements + 10 {
		sent = append(sent, w.endorsement(root, other.PublicKey(), func(en *release.Endorsement) { en.Issued = en.Issued.Add(-time.Duration(i) * time.Second) }))
	}
	sent = append(sent, w.endorsement(root, fleetKey.PublicKey(), revoke))
	if _, err := k.take(sent, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.at(time.Now()).Open(signedBy(t, sample("1"), fleetKey)); err == nil || !strings.Contains(err.Error(), "was withdrawn") {
		t.Errorf("the revocation was dropped: %v", err)
	}
	if !strings.Contains(logged.String(), "dropped=11") {
		t.Errorf("logged %q", logged.String())
	}
}

// The machine compares the service's address with an endorsement's as the
// service does.
func TestEndorsementForThisService(t *testing.T) {
	root, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	fleetKey, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, signer: root}
	e := w.endorsement(root, fleetKey.PublicKey(), func(en *release.Endorsement) { en.Fleets = []string{"https://fleet.example.org"} })
	r := signedBy(t, sample("1"), fleetKey)
	for service, want := range map[string]bool{
		"https://fleet.example.org":         true,
		"https://Fleet.Example.org/":        true,
		"https://fleet.example.org:443":     true,
		"https://fleet.example.org.":        true,
		"https://fleet.example.org.:443/":   true,
		"https://fleet.example.org:8443":    false,
		"https://other.example.org":         false,
		"https://fleet.example.org/a":       false,
		"https://fleet.example.org.example": false,
	} {
		cfg := &Config{Service: service, ReleaseKeys: []string{release.FormatPublicKey(root.PublicKey())}, stateDir: t.TempDir()}
		if err := cfg.complete(); err != nil {
			t.Fatalf("%s: %v", service, err)
		}
		k := openKeyring(cfg, slog.New(slog.DiscardHandler))
		if _, err := k.take([]*release.Envelope{e}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := k.at(time.Now()).Open(r); (err == nil) != want {
			t.Errorf("%s: %v", service, err)
		}
	}
}

// Epochs are of each release name: a key endorsed for some names that signs
// a high epoch holds back only releases of that name.
func TestEpochsPerName(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		fleetKey, err := release.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		e := w.endorsement(w.signer, fleetKey.PublicKey(), func(en *release.Endorsement) { en.Names = []string{"example-*"} })
		high := sample("2")
		high.Name, high.Epoch = "example-x", 1<<30
		g := w.fleet.Want(api.Desired{Release: signedBy(t, high, fleetKey), Endorsements: []*release.Envelope{e}})
		w.until("example-x proven", 2*time.Hour, func() bool {
			s := w.agent.store.get()
			return w.runs("ep", "2") && w.settled(g) && s.Epochs["example-x"] == 1<<30
		})
		if s := w.agent.store.get(); s.MaxEpoch != 1 || s.Epochs["sample"] != 1 {
			t.Errorf("max epoch %d, epochs %v", s.MaxEpoch, s.Epochs)
		}

		// The machine's own release of another name runs at a lower epoch.
		g = w.want(sample("3"))
		w.until("version 3", 2*time.Hour, func() bool { return w.runs("ep", "3") && w.settled(g) })

		// One of the same name below its epoch does not, whoever signed it.
		low := sample("4")
		low.Name = "example-x"
		g = w.want(low)
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "this machine has run epoch 1073741824 of example-x"))
	})
}

// A state from before epochs were kept by name keeps its epoch for the
// releases that it ran, and the state that this version writes is read by an
// older one.
func TestEpochsOfAnOlderState(t *testing.T) {
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ran := sample("1")
	ran.Epoch = 3
	good := &api.Desired{Generation: "g1", Release: signedBy(t, ran, key)}
	other := sample("2")
	other.Name = "other"
	desired := &api.Desired{Generation: "g2", Release: signedBy(t, other, key)}
	for name, c := range map[string]struct {
		s    State
		want map[string]int
	}{
		"good":            {State{MaxEpoch: 3, Good: good, Desired: desired}, map[string]int{"sample": 3}},
		"applied":         {State{MaxEpoch: 3, Good: good, Desired: desired, Applied: "g2"}, map[string]int{"sample": 3, "other": 3}},
		"nothing ran":     {State{MaxEpoch: 3}, map[string]int{}},
		"no epoch":        {State{Good: good}, map[string]int{}},
		"a newer version": {State{MaxEpoch: 3, Good: good, Epochs: map[string]int{"other": 5}}, map[string]int{"other": 5}},
	} {
		dir := t.TempDir()
		data, err := json.Marshal(c.s)
		if err != nil {
			t.Fatal(err)
		}
		if c.s.Epochs == nil {
			// As an older version wrote it.
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			delete(m, "epochs")
			if data, err = json.Marshal(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "state.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := openStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.get().Epochs; !maps.Equal(got, c.want) || got == nil {
			t.Errorf("%s: %v", name, got)
		}
		// Kept as it is from then on.
		if err := st.update(func(s *State) { s.Epochs = epochRan(s.Epochs, "later", 1) }); err != nil {
			t.Fatal(err)
		}
		written, err := os.ReadFile(filepath.Join(dir, "state.json")) //nolint:gosec // below t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		// An older version reads it.
		var older struct {
			MaxEpoch int          `json:"max_epoch"`
			Good     *api.Desired `json:"good"`
		}
		if err := json.Unmarshal(written, &older); err != nil || older.MaxEpoch != c.s.MaxEpoch {
			t.Errorf("%s: an older version reads %+v, %v", name, older, err)
		}
	}
	// The epoch of the name is what counts.
	trust := release.Keys([]*mldsa.PublicKey{key.PublicKey()})
	epochs := map[string]int{"sample": 3}
	allow := &Policy{Images: []string{"reg.test/"}, HostNetwork: true, DockerSocket: true}
	if _, err := makePlan(&api.Desired{Release: signedBy(t, other, key)}, trust, allow, epochs, "linux/amd64", ""); err != nil {
		t.Errorf("other name: %v", err)
	}
	if _, err := makePlan(&api.Desired{Release: signedBy(t, sample("2"), key)}, trust, allow, epochs, "linux/amd64", ""); err == nil ||
		!strings.Contains(err.Error(), "withdrawn") {
		t.Errorf("same name: %v", err)
	}
}
