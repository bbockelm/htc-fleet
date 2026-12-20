package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/server"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

// maxLive is how many of the pretend machines really talk to the service. The
// others are only entries in its database.
const maxLive = 3

// fleet is the demo's pretend machines.
type fleet struct {
	db     *store.Store // the service's, opened a second time
	dir    string       // for the live ones' keys and trails
	url    string
	log    *slog.Logger
	actors []store.Actor
	live   []*testhost.Host
}

// demoOwner is who owns a pretend machine. The first is olive, who can sign
// in.
func demoOwner(issuer string, i int) store.Actor {
	first := []string{"Ada", "Ben", "Cleo", "Dana", "Emil", "Fay", "Gus", "Hana", "Ivan", "Jo"}
	last := []string{"Abbott", "Brandt", "Cho", "Diaz"}
	if i == 0 {
		return store.Actor{Principal: issuer + ",olive", Name: people[0].Name}
	}
	i = (i - 1) % (len(first) * len(last))
	name := first[i%len(first)] + " " + last[i/len(first)]
	return store.Actor{Principal: fmt.Sprintf("%s,person-%d", issuer, i), Name: name}
}

// populate makes n pretend machines, unless there are machines already.
func (f *fleet) populate(ctx context.Context, dbPath, repo string, n int) error {
	clock := time.Now()
	db, err := store.Open(dbPath, func() time.Time { return clock })
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	hosts, err := db.Hosts(ctx)
	if err != nil {
		return err
	}
	for i := range min(n, maxLive) {
		h, err := f.liveHost(i)
		if err != nil {
			return err
		}
		f.live = append(f.live, h)
		if len(hosts) > 0 {
			continue
		}
		if _, err := db.Register(ctx, f.actors[0], h.Public(), h.Machine.Hostname, "default"); err != nil {
			return err
		}
	}
	if len(hosts) > 0 {
		return nil
	}
	releases, err := sampleReleases(repo)
	if err != nil {
		return err
	}
	start := clock
	// Of the n, the last ones joined from the example list.
	listed := 0
	if n-maxLive >= knownJoined {
		listed = knownJoined
	}
	for i := maxLive; i < n-listed; i++ {
		p := pretend(i)
		clock = start.Add(-p.age)
		id, err := f.add(ctx, p, db, f.actors[i%len(f.actors)], releases, start, &clock)
		if err != nil {
			return fmt.Errorf("machine %s: %w", id, err)
		}
	}
	clock = start
	// The rest are filled in when the demo is running.
	if err := pretendActive(ctx, db, f.dir, f.actors[0].Principal, start, fullHistory); err != nil {
		return err
	}
	if listed == 0 {
		return nil
	}
	return f.knownMachines(ctx, db, &clock)
}

func (f *fleet) liveHost(i int) (*testhost.Host, error) {
	name := fmt.Sprintf("live-%d", i+1)
	dir := filepath.Join(f.dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	h := testhost.New(f.url, name+".demo.example.org")
	h.Machine.Zygote = "v1.1.0"
	var err error
	if h.Key, err = signingKey(filepath.Join(dir, "key.pem")); err != nil {
		return nil, err
	}
	t, err := testhost.OpenTrail(dir, name)
	if err != nil {
		return nil, err
	}
	h.Registered, h.Feed = true, &testhost.Feed{Trail: t, Every: 3 * time.Second}
	h.SendsLogs = i != maxLive-1 // the last one's owner turned them off
	return h, nil
}

// sampleReleases are the releases in the sample repository, by version.
func sampleReleases(repo string) (map[string]*release.Envelope, error) {
	out := map[string]*release.Envelope{}
	for _, v := range []string{"1.0", "1.1"} {
		b, err := os.ReadFile(filepath.Join(repo, "releases", "sample-"+v+".json")) //nolint:gosec // in the demo's directory
		if errors.Is(err, os.ErrNotExist) {
			continue // the person changed the repository
		}
		var e release.Envelope
		if err == nil {
			err = json.Unmarshal(b, &e)
		}
		if err != nil {
			return nil, err
		}
		out[v] = &e
	}
	return out, nil
}

// pretender is a machine that is only an entry in the database.
type pretender struct {
	n       int
	name    string
	age     time.Duration // since it was added
	quiet   time.Duration // since it was in touch
	next    bool          // has the profile "next"
	kind    int           // what is special about it, if anything
	machine api.Machine
}

// pretend makes up machine n, the same way every time.
func pretend(n int) *pretender {
	places := []string{"library", "physics", "lab", "workshop", "cluster"}
	versions := []string{"v1.2.0", "v1.2.0", "v1.2.0", "v1.1.0", "v1.10.0-rc1", "v1.0.9", "v1.0.10"}
	arch, product, cpus := "amd64", "Rack Server 2", 64
	if n%3 == 0 {
		arch, product, cpus = "arm64", "Desk Computer 5", 20
	}
	p := &pretender{n: n, name: fmt.Sprintf("%s-%d", places[n%len(places)], n), next: n%5 == 0, kind: n % 40,
		age: time.Duration(n%400+1) * 7 * time.Hour}
	p.machine = api.Machine{Hostname: p.name + ".example.org", Product: product, Arch: arch, OS: "Demo Linux 10", CPUs: cpus, MemoryMB: cpus * 4096,
		Zygote: versions[n%len(versions)]}
	if n%4 == 0 {
		p.machine.GPU = "Demo GPU"
	}
	return p
}

// What is special about some machines, by pretender.kind.
const (
	kindAway = iota + 1
	kindLongAway
	kindFailed
	kindPaused
	kindSuspended
	kindRevoked
	kindNew
	kindUpdatesOff
	kindPackage
)

func (f *fleet) add(ctx context.Context, p *pretender, db *store.Store, owner store.Actor, releases map[string]*release.Envelope, now time.Time, clock *time.Time) (string, error) {
	profile, version, values := "default", "1.0", map[string]string{"greeting": "hello"}
	if p.next {
		profile, version, values = "next", "1.1", map[string]string{"log_level": "debug", "site": fmt.Sprintf("building-%d", p.n%9)}
	}
	staff := f.staff()
	key, err := release.GenerateKey()
	if err != nil {
		return p.name, err
	}
	h, err := db.Register(ctx, owner, key.PublicKey(), p.name, profile)
	if err != nil {
		return p.name, err
	}
	if p.next {
		site := values["site"]
		if err := db.SetValues(ctx, owner, h.ID, map[string]*string{"site": &site}, false); err != nil {
			return h.ID, err
		}
	}
	if p.kind == kindNew {
		return h.ID, nil
	}
	switch p.kind {
	case kindAway:
		p.quiet = 5 * time.Hour
	case kindLongAway:
		p.quiet = time.Duration(p.n%6+1) * 24 * time.Hour
	}
	*clock = now.Add(-min(p.quiet, p.age))
	s := p.status(*clock)
	if e := releases[version]; e != nil {
		s.ReleaseDigest = e.Digest()
		s.Generation = server.Generation(&api.Desired{Release: e, Values: values, Suspended: p.kind == kindSuspended})
	}
	if err := db.SaveStatus(ctx, h.ID, s, func(*api.Status) []string { return []string{"Started the release sample " + version + "."} }); err != nil {
		return h.ID, err
	}
	switch p.kind {
	case kindSuspended:
		err = db.SetSuspended(ctx, staff, h.ID, true)
	case kindRevoked:
		err = db.Revoke(ctx, owner, h.ID)
	}
	return h.ID, err
}

func (p *pretender) status(at time.Time) *api.Status {
	s := &api.Status{SelfUpdate: api.SelfUpdateOn, SendsLogs: true, Machine: p.machine, Time: at, ReleaseFormats: release.Formats, ReleaseFeatures: release.Features}
	state := "running"
	switch p.kind {
	case kindPaused:
		state, s.OwnerPaused = "stopped", true
	case kindSuspended:
		state = "stopped"
	case kindUpdatesOff:
		s.SelfUpdate = api.SelfUpdateOff
	case kindPackage:
		s.SelfUpdate = api.SelfUpdatePackage
	}
	for _, name := range []string{"worker", "monitor"} {
		s.Components = append(s.Components, api.ComponentStatus{Name: name, Image: image, State: state, Since: at})
	}
	if p.kind == kindFailed {
		s.Components[0].State, s.Components[0].Error = "failed", "exited with status 1 five times"
	}
	return s
}

// keepInTouch makes the machines that are not away look as if they went on
// talking to the service.
func (f *fleet) keepInTouch(ctx context.Context) error {
	hosts, err := f.db.Hosts(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, h := range hosts {
		if h.State == store.StateActive && h.Status != nil && now.Sub(h.SeenAt) < 30*time.Minute {
			if err := f.db.Seen(ctx, h, "192.0.2.1"); err != nil {
				return err
			}
		}
	}
	return pretendActive(ctx, f.db, f.dir, f.actors[0].Principal, now, 0)
}

// run plays the machines until ctx ends.
func (f *fleet) run(ctx context.Context) {
	var live sync.WaitGroup
	defer live.Wait()
	for _, h := range f.live {
		live.Go(func() {
			defer func() { _ = h.Feed.Trail.Close() }()
			for ctx.Err() == nil {
				err := h.Run(ctx, func(string, any) {})
				if testhost.Code(err) == "host_revoked" {
					return
				}
				if ctx.Err() == nil {
					f.log.Warn("a pretend machine starts again", "name", h.Machine.Hostname, "err", err)
				}
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
				}
			}
		})
	}
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	for {
		if err := f.keepInTouch(ctx); err != nil && ctx.Err() == nil {
			f.log.Warn("the pretend machines were not kept in touch", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// startFleet makes the pretend machines and plays them until ctx ends or stop
// is called.
func startFleet(ctx context.Context, o *Options, cfg *config.Config, dir string) (stop func(), err error) {
	if o.Machines <= 0 {
		return func() {}, nil
	}
	f := &fleet{dir: filepath.Join(dir, "machines"), url: cfg.PublicURL, log: o.Logger}
	for i := range 41 {
		f.actors = append(f.actors, demoOwner(cfg.OIDC.Issuer, i))
	}
	dbPath := filepath.Join(cfg.DataDir, store.FileName)
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	if err := f.populate(ctx, dbPath, cfg.Git.Repository, o.Machines); err != nil {
		return nil, err
	}
	if f.db, err = store.Open(dbPath, time.Now); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var done sync.WaitGroup
	done.Go(func() { f.run(ctx) })
	return func() {
		cancel()
		done.Wait()
		_ = f.db.Close()
	}, nil
}
