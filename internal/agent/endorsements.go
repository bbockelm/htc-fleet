package agent

import (
	"crypto/mldsa"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/release"
)

// endorsementsFile, in the state directory, holds the endorsements that the
// agent took: of each key, the one issued last that a key of
// FLEET_RELEASE_KEYS signed. Only the agent writes it, and it reads it
// against FLEET_RELEASE_KEYS again at every start.
const endorsementsFile = "endorsements.json"

// maxEndorsements is the most endorsements that the agent reads of what the
// service sends at once. Revocations are read first.
const maxEndorsements = 256

// keyring is what the agent trusts to sign releases: FLEET_RELEASE_KEYS, and
// the keys that they endorse for this machine's service.
type keyring struct {
	path  string
	roots []*mldsa.PublicKey
	fleet string
	log   *slog.Logger

	mu    sync.Mutex
	trust *release.Trust
}

type keptEndorsements struct {
	Endorsements []*release.Envelope `json:"endorsements"`
}

func openKeyring(cfg *Config, log *slog.Logger) *keyring {
	k := &keyring{path: filepath.Join(cfg.stateDir, endorsementsFile), roots: cfg.keys, fleet: cfg.fleetAddress(), log: log}
	var kept keptEndorsements
	if err := readJSON(k.path, &kept); err != nil {
		log.Error("could not read the endorsements of release keys", "error", err)
	}
	now := time.Now()
	// Their time of issue was checked when they were taken.
	got, err := release.ReopenEndorsements(kept.Endorsements, k.roots)
	if err != nil {
		log.Warn("some endorsements of release keys that were kept are not signed by a key of FLEET_RELEASE_KEYS, and are dropped",
			"error", err)
	}
	k.trust = release.NewTrust(k.roots, k.fleet, now, got...)
	return k
}

// take adds what the service sent to what is kept. It returns the
// endorsements that are newly in effect, and why some of what was sent could
// not be taken.
func (k *keyring) take(sent []*release.Envelope, now time.Time) ([]*release.Endorsed, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	held := k.trust.Envelopes()
	var fresh []*release.Envelope
	for _, e := range sent {
		if e != nil && !slices.ContainsFunc(held, e.Same) {
			fresh = append(fresh, e)
		}
	}
	if len(fresh) == 0 {
		return nil, nil
	}
	if len(fresh) > maxEndorsements {
		// Which are revocations is read before they are verified, only to
		// put them first.
		var revocations, others []*release.Envelope
		for _, e := range fresh {
			if revokes(e) {
				revocations = append(revocations, e)
			} else {
				others = append(others, e)
			}
		}
		k.log.Warn("the service sent more endorsements of release keys than are read at once; the rest are dropped",
			"sent", len(fresh), "read", maxEndorsements, "dropped", len(fresh)-maxEndorsements)
		fresh = append(revocations, others...)[:maxEndorsements]
	}
	got, refused := release.OpenEndorsements(fresh, k.roots, now)
	next := release.NewTrust(k.roots, k.fleet, now, append(k.trust.Endorsed(), got...)...)
	var changed []*release.Endorsed
	for _, d := range next.Endorsed() {
		if !slices.ContainsFunc(held, d.Envelope.Same) {
			changed = append(changed, d)
		}
	}
	if len(changed) == 0 {
		return nil, refused
	}
	// Kept in memory even if the disk fails: the service sends them again.
	k.trust = next
	if err := writeJSON(k.path, keptEndorsements{next.Envelopes()}); err != nil {
		k.log.Error("could not keep the endorsements of release keys", "error", err)
	}
	return changed, refused
}

// revokes reports whether e says that it is a revocation, without checking
// its signature.
func revokes(e *release.Envelope) bool {
	var en struct {
		Revoked bool `json:"revoked"`
	}
	return json.Unmarshal(e.Payload, &en) == nil && en.Revoked
}

// at is what the agent trusts at now.
func (k *keyring) at(now time.Time) *release.Trust {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.trust.At(now)
}

// ReleaseKey is a key that the machine trusts to sign releases, and where it
// came from.
type ReleaseKey struct {
	ID string `json:"id"`
	// From is where FLEET_RELEASE_KEYS was set, for the machine's own keys,
	// or empty for an endorsed key.
	From string `json:"from,omitempty"`
	// EndorsedBy is the ID of the key that endorsed it, and Issued when.
	EndorsedBy string     `json:"endorsed_by,omitempty"`
	Issued     *time.Time `json:"issued,omitempty"`
	// Signs says what it may sign, and Problem why it signs nothing now.
	Signs   string `json:"signs"`
	Problem string `json:"problem,omitempty"`
	Note    string `json:"note,omitempty"`
}

// keys lists the keys that the machine trusts, its own first.
func (k *keyring) keys(from string, now time.Time) []ReleaseKey {
	t := k.at(now)
	var out []ReleaseKey
	for _, r := range t.Roots() {
		out = append(out, ReleaseKey{ID: release.KeyID(r), From: from, Signs: "any release"})
	}
	for _, d := range t.Endorsed() {
		if slices.ContainsFunc(out, func(r ReleaseKey) bool { return r.ID == d.KeyID }) {
			continue
		}
		issued := d.Issued
		out = append(out, ReleaseKey{ID: d.KeyID, EndorsedBy: d.By, Issued: &issued, Signs: d.Scope(),
			Problem: d.Problem(k.fleet, now), Note: d.Note})
	}
	return out
}
