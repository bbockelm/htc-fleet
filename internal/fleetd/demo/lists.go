package demo

import (
	"context"
	"crypto/mldsa"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/approvals"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

// ListFile is the example list of known machines in the demo's directory, for
// staff to upload.
const ListFile = "known-machines.csv"

// knownJoined is how many machines of the example list joined.
const knownJoined = 2

// knownMachine is a pretend machine that a list has.
type knownMachine struct {
	hostname, serial string
	asks             bool   // asks to join before the list is approved
	later            bool   // asks after it
	says             string // a serial number other than the list's, if not empty
	key              *mldsa.PrivateKey
}

// knownMachines makes a list that staff approved, of which some machines
// joined, and writes another to upload, of machines that are waiting.
func (f *fleet) knownMachines(ctx context.Context, db *store.Store, clock *time.Time) error {
	start := *clock
	staff := f.staff()
	approved := []*knownMachine{
		{hostname: "physics-a.example.org", serial: "C02DEMO01", asks: true},
		{hostname: "physics-b.example.org", serial: "C02DEMO02", later: true, says: "C02DEMO99"},
		{hostname: "physics-c.example.org", serial: "C02DEMO03", later: true},
		{hostname: "physics-d.example.org", serial: "C02DEMO04"},
	}
	l := &approvals.List{Group: "Physics lab", Source: "Jamf inventory", Profile: "default", Expires: start.Add(30 * 24 * time.Hour)}
	for i, m := range approved {
		*clock = start.Add(-70*time.Minute + time.Duration(i)*time.Minute)
		id, err := f.knownKey(ctx, db, m, *clock)
		if err != nil {
			return err
		}
		l.Keys = append(l.Keys, approvals.Key{ApprovedKey: api.ApprovedKey{Thumbprint: id, Serial: m.serial, Hostname: m.hostname}})
	}
	*clock = start.Add(-time.Hour)
	if _, _, err := db.ApproveList(ctx, staff, l, "", nil); err != nil {
		return err
	}
	*clock = start.Add(-30 * time.Minute)
	for _, m := range approved {
		if m.later {
			if err := f.ask(ctx, db, m, *clock); err != nil {
				return err
			}
		}
	}

	*clock = start.Add(-20 * time.Minute)
	rows := []string{"Serial Number,Thumbprint,Hostname,Department"}
	for i, m := range []*knownMachine{
		{hostname: "chem-1.example.org", serial: "C02CHEM01", asks: true},
		{hostname: "chem-2.example.org", serial: "C02CHEM02", asks: true},
		{hostname: "chem-3.example.org", serial: "C02CHEM03", asks: true, says: "C02CHEM30"},
		{hostname: "chem-4.example.org", serial: "C02CHEM04"},
		{hostname: "chem-5.example.org", serial: "C02CHEM05"},
	} {
		*clock = clock.Add(time.Duration(i) * time.Minute)
		id, err := f.knownKey(ctx, db, m, *clock)
		if err != nil {
			return err
		}
		rows = append(rows, strings.Join([]string{m.serial, id, m.hostname, "Chemistry"}, ","))
	}
	*clock = start
	return os.WriteFile(filepath.Join(filepath.Dir(f.dir), ListFile), []byte(strings.Join(rows, "\r\n")+"\r\n"), 0o600)
}

// staff is the demo's member of staff.
func (f *fleet) staff() store.Actor {
	return store.Actor{Principal: strings.TrimSuffix(f.actors[0].Principal, people[0].Sub) + people[1].Sub, Name: people[1].Name}
}

// knownKey makes a key for a machine and, if it asks first, a request to join.
// It returns the key's thumbprint.
func (f *fleet) knownKey(ctx context.Context, db *store.Store, m *knownMachine, at time.Time) (string, error) {
	var err error
	if m.key, err = release.GenerateKey(); err != nil {
		return "", err
	}
	if m.asks {
		err = f.ask(ctx, db, m, at)
	}
	return api.KeyThumbprint(m.key.PublicKey()), err
}

// ask makes a request of a machine to join, which nobody can answer with a
// code.
func (f *fleet) ask(ctx context.Context, db *store.Store, m *knownMachine, at time.Time) error {
	id := api.KeyThumbprint(m.key.PublicKey())
	src := store.Source{Address: "192.0.2.80", Networks: []string{"192.0.2.0/24"}}
	lim := store.EnrollLimits{ApprovalLifetime: 14 * 24 * time.Hour, MaxPerSource: 1000, MaxTotal: 10_000}
	if _, err := db.RegisterClient(ctx, m.key.PublicKey(), src, lim); err != nil {
		return err
	}
	said := api.Machine{Hostname: m.hostname, Serial: m.serial, Product: "Desk Computer 5", Arch: "arm64", OS: "Demo Linux 10", CPUs: 12,
		MemoryMB: 32768, Zygote: "v1.2.0"}
	if m.says != "" {
		said.Serial = m.says
	}
	_, err := db.Ask(ctx, id, said, src, lim, func(ctx context.Context) (string, error) {
		c, err := db.OAuth().GetClient(ctx, id)
		if err != nil {
			return "", err
		}
		sig := "demo-" + id
		r := oauth2.NewDeviceAuthorizeRequest()
		r.ID, r.Client, r.Session = sig, c, &oauth2.DefaultSession{}
		r.UserCodeSignature = sig
		r.Session.SetExpiresAt(oauth2.DeviceCode, at.Add(15*time.Minute))
		return sig, db.OAuth().CreateDeviceCodeSession(ctx, sig, r)
	})
	if err != nil {
		return fmt.Errorf("%s: %w", m.hostname, err)
	}
	return nil
}
