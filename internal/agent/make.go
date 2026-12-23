package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/internal/agent/dockerproxy"
	"github.com/bbockelm/htc-fleet/internal/docker"
	"github.com/bbockelm/htc-fleet/release"
)

// shared holds what containers see of this program:
//
//	RUN/host/                        what components may know about the machine
//	STATE/components/NAME/config/    the rendered files
//	STATE/components/NAME/token/     the pool token
//	STATE/components/NAME/record     what the container has been given
//
// The files are not below RUN because that is usually mounted noexec, and some
// of them are programs.
type shared struct {
	run, state string
	localtime  string     // the machine's time zone
	recordsMu  sync.Mutex // the record files, which makers and the engine write

	ownerMu sync.Mutex // RUN/host/owner
	paused  bool
	metered bool
}

func openShared(cfg *Config) (*shared, error) {
	r := &shared{run: cfg.runDir, state: cfg.stateDir, localtime: "/etc/localtime"}
	return r, errors.Join(
		makeDir(r.run, 0o755),
		makeDir(filepath.Join(r.run, "host"), 0o755),
		makeDir(filepath.Join(r.state, "components"), 0o700),
	)
}

func (r *shared) component(name string) string { return filepath.Join(r.state, "components", name) }

// clear deletes what is left of containers that somebody else removed.
func (r *shared) clear() error {
	dir := filepath.Join(r.state, "components")
	entries, err := os.ReadDir(dir)
	errs := []error{err}
	for _, entry := range entries {
		errs = append(errs, os.RemoveAll(filepath.Join(dir, entry.Name())))
	}
	return errors.Join(errs...)
}

func (r *shared) record(name string) *record {
	var rec record
	if readJSON(filepath.Join(r.component(name), "record"), &rec) != nil {
		return &record{}
	}
	return &rec
}

// records returns every record by component.
func (r *shared) records() map[string]*record {
	out := map[string]*record{}
	entries, _ := os.ReadDir(filepath.Join(r.state, "components"))
	for _, entry := range entries {
		if rec := r.record(entry.Name()); rec.Container != "" {
			out[entry.Name()] = rec
		}
	}
	return out
}

func (r *shared) saveRecord(name string, rec *record) error {
	r.recordsMu.Lock()
	defer r.recordsMu.Unlock()
	return r.writeRecord(name, rec)
}

func (r *shared) writeRecord(name string, rec *record) error {
	if err := makeDir(r.component(name), 0o700); err != nil {
		return err
	}
	return writeJSON(filepath.Join(r.component(name), "record"), rec)
}

// updateRecord saves a record only over the record of the same container. It
// returns whether it did.
func (r *shared) updateRecord(name string, rec *record) (bool, error) {
	r.recordsMu.Lock()
	defer r.recordsMu.Unlock()
	if r.record(name).Container != rec.Container {
		return false, nil
	}
	return true, r.writeRecord(name, rec)
}

// setOwner tells components what the owner wants.
func (r *shared) setOwner(paused bool) error {
	r.ownerMu.Lock()
	defer r.ownerMu.Unlock()
	r.paused = paused
	return r.writeOwner()
}

// setMetered tells components whether the machine's network is metered.
func (r *shared) setMetered(metered bool) error {
	r.ownerMu.Lock()
	defer r.ownerMu.Unlock()
	r.metered = metered
	return r.writeOwner()
}

func (r *shared) writeOwner() error {
	word := func(b bool) string {
		if b {
			return "True"
		}
		return "False"
	}
	return writeFile(r.run, filepath.Join(r.run, "host", "owner"),
		[]byte("OwnerPaused = "+word(r.paused)+"\nNetworkMetered = "+word(r.metered)+"\n"), 0o644)
}

// maxLocaltime is the most of a time zone file that is copied.
const maxLocaltime = 64 << 10

// setLocaltime gives components the machine's time zone, in host/localtime:
// a copy of /etc/localtime, or an empty file, which means UTC, where there is
// none. A copy that cannot be made is removed.
func (r *shared) setLocaltime() (err error) {
	target := filepath.Join(r.run, "host", "localtime")
	defer func() {
		if err == nil {
			return
		}
		if gone := os.Remove(target); gone != nil && !errors.Is(gone, fs.ErrNotExist) {
			err = errors.Join(err, gone)
		}
	}()
	var data []byte
	f, err := os.Open(r.localtime)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A link to a zone that is not installed says nothing.
		if _, lerr := os.Lstat(r.localtime); lerr == nil {
			return err
		}
	case err != nil:
		return err
	default:
		defer func() { _ = f.Close() }()
		if data, err = io.ReadAll(io.LimitReader(f, maxLocaltime+1)); err != nil {
			return err
		}
		if len(data) > maxLocaltime {
			return fmt.Errorf("%s is over %d bytes", r.localtime, maxLocaltime)
		}
	}
	return writeFile(r.run, target, data, 0o644)
}

// reloadHash covers the files that can change under a running component.
func reloadHash(c *release.Component) string {
	var files []release.File
	for _, f := range c.Files {
		if f.Reload {
			files = append(files, f)
		}
	}
	return hash(files)
}

// maker makes one container. It has all it needs, so that it can work on the
// side.
type maker struct {
	docker dockerAPI
	jobs   jobSockets
	// jobLabels and reserved go into the policy of a socket for jobs: the
	// job labels of every component, and the names of components and their
	// containers.
	jobLabels, reserved []string
	cfg                 *Config
	files               *shared
	collector           *collector
	info                docker.Info
	store               *store
	pull                func(context.Context, string) error
	loadProfile         func(ctx context.Context, component, text string) (string, error)
	gpus                bool // the host has GPUs to give
	part                *part
	token               string // empty if there is none
}

func (e *engine) newMaker(p *part) *maker {
	m := &maker{
		docker: e.docker, jobs: e.jobs, cfg: e.cfg, files: e.files, collector: e.collector, info: *e.info, store: e.store,
		pull: e.pull, loadProfile: e.loadProfile, gpus: e.gpus, part: p,
	}
	if p.c.TokenFile != "" && e.tokens.valid() {
		m.token = e.tokens.current.Token
	}
	if p.c.DockerJobs != nil {
		m.jobLabels, m.reserved = e.jobLabelsAndNames()
	}
	return m
}

// start makes the container and starts it, in place of old if that is not nil.
// It returns the container's ID.
func (m *maker) start(ctx context.Context, old *box) (id string, err error) {
	c := m.part.c
	if old != nil {
		m.collector.finish(ctx, old)
		if err := m.docker.Remove(ctx, old.ID); err != nil {
			return "", err
		}
	}
	cfg, err := m.prepare(ctx)
	if err != nil {
		return "", err
	}
	id, err = m.docker.Create(ctx, m.cfg.containerPrefix+c.Name, cfg)
	if docker.IsConflict(err) {
		return "", fmt.Errorf("another container in Docker is named %s, and was not made by htc-zygote", m.cfg.containerPrefix+c.Name)
	}
	if err != nil {
		return "", err
	}
	rec := &record{Container: id, Files: reloadHash(c), NoGPUs: c.GPUs && !m.gpus, NoDockerJobs: c.DockerJobs != nil && !m.dockerJobs()}
	if m.token != "" {
		rec.Token = hash(m.token)
	}
	if err := m.files.saveRecord(c.Name, rec); err != nil {
		return "", err
	}
	if err := m.docker.Start(ctx, id); err != nil {
		return "", errors.Join(err, m.docker.Remove(context.WithoutCancel(ctx), id))
	}
	return id, nil
}

// prepare gets everything ready for the create request, and returns it.
func (m *maker) prepare(ctx context.Context) (*docker.ContainerConfig, error) {
	c := m.part.c
	if c.IsProcess() {
		return m.processConfig(), m.writeFiles(false)
	}
	if err := m.pull(ctx, pinned(c.Image)); err != nil {
		return nil, err
	}
	mounts, err := m.mounts(ctx)
	if err != nil {
		return nil, err
	}
	profile := ""
	if c.AppArmor != "" && m.info.AppArmor() {
		if profile, err = m.loadProfile(ctx, c.Name, c.AppArmor); err != nil {
			return nil, err
		}
		if err := m.store.update(func(s *State) { s.Profiles = addOnce(s.Profiles, profile) }); err != nil {
			return nil, err
		}
	}
	var jobs *dockerproxy.Policy
	if c.DockerJobs != nil && m.dockerJobs() {
		if jobs, err = m.jobPolicy(profile); err != nil {
			return nil, err
		}
		if err := m.bindVolumes(ctx, jobs); err != nil {
			return nil, fmt.Errorf("the volumes of binds for jobs: %w", err)
		}
		dir, err := m.jobs.Serve(c.Name, jobs)
		if err != nil {
			return nil, fmt.Errorf("the Docker socket for jobs: %w", err)
		}
		if err := m.noteJobSocket(jobs); err != nil {
			return nil, fmt.Errorf("the Docker socket for jobs: %w", err)
		}
		mounts = append(mounts, docker.Mount{Type: "bind", Source: dir, Target: jobsMount,
			BindOptions: &docker.BindOptions{Propagation: "rprivate"}})
	}
	if err := m.writeFiles(false); err != nil {
		return nil, err
	}
	cfg := m.config(mounts, profile)
	if jobs != nil {
		cfg.Env = slices.DeleteFunc(cfg.Env, func(e string) bool { return strings.HasPrefix(e, "DOCKER_HOST=") })
		cfg.Env = append(cfg.Env, "DOCKER_HOST=unix://"+release.DockerJobsSocket)
		slices.Sort(cfg.Env)
	}
	return cfg, nil
}

// processConfig is the create request of a process: Cmd is the program and
// its arguments.
func (m *maker) processConfig() *docker.ContainerConfig {
	c := m.part.c
	meta, _ := json.Marshal(m.part.meta)
	cfg := &docker.ContainerConfig{
		User: c.User, Cmd: append([]string{c.Program}, c.Command...),
		Labels: map[string]string{labelComponent: c.Name, labelSpec: m.part.hash, labelMeta: string(meta)},
	}
	for name, value := range c.Env {
		cfg.Env = append(cfg.Env, name+"="+value)
	}
	slices.Sort(cfg.Env)
	return cfg
}

// mounts checks and prepares what the component mounts.
func (m *maker) mounts(ctx context.Context) ([]docker.Mount, error) {
	c := m.part.c
	var out []docker.Mount
	bind := func(source, target string, readOnly bool) {
		out = append(out, docker.Mount{Type: "bind", Source: source, Target: target, ReadOnly: readOnly,
			BindOptions: &docker.BindOptions{Propagation: "rprivate"}})
	}
	for _, mt := range c.Mounts {
		if mt.Type == "volume" {
			v, err := m.docker.CreateVolume(ctx, docker.Volume{Name: mt.Source, Labels: map[string]string{labelVolume: mt.Source}})
			if err != nil {
				return nil, err
			}
			if v.Labels[labelVolume] == "" || v.Labels[labelBind] != "" {
				return nil, fmt.Errorf("another volume in Docker is named %s, and was not made by htc-zygote for a component", mt.Source)
			}
			out = append(out, docker.Mount{Type: "volume", Source: mt.Source, Target: mt.Target, ReadOnly: mt.ReadOnly})
			continue
		}
		if mt.Create {
			if err := makeBindSource(mt.Source); err != nil {
				return nil, fmt.Errorf("could not make %s: %w", mt.Source, err)
			}
		}
		if _, err := os.Lstat(mt.Source); errors.Is(err, fs.ErrNotExist) {
			if mt.Optional {
				continue
			}
			return nil, fmt.Errorf("%s does not exist", mt.Source)
		}
		if err := checkBindSource(mt); err != nil {
			return nil, err
		}
		bind(mt.Source, mt.Target, mt.ReadOnly)
	}
	dir := m.files.component(c.Name)
	if len(c.Files) > 0 {
		bind(filepath.Join(dir, "config"), c.ConfigDir, true)
	}
	if c.TokenFile != "" {
		bind(filepath.Join(dir, "token"), path.Dir(c.TokenFile), true)
	}
	if c.DockerSocket {
		bind(DockerSocket, "/var/run/docker.sock", false)
	}
	return out, nil
}

// writeFiles writes the rendered files and the token, each by rename. With
// reload set, only those that may change under a running container. A process
// has them in its own directories of the host.
func (m *maker) writeFiles(reload bool) error {
	c := m.part.c
	dir := m.files.component(c.Name)
	if err := makeDir(dir, 0o700); err != nil {
		return err
	}
	config, tokenDir, tmp := filepath.Join(dir, "config"), filepath.Join(dir, "token"), dir
	if c.IsProcess() {
		config, tokenDir, tmp = c.ConfigDir, path.Dir(c.TokenFile), ""
	}
	switch {
	case c.IsProcess() && c.ConfigDir != "":
		if err := hostDir(config, 0o755, !reload); err != nil {
			return err
		}
	case len(c.Files) > 0 && !c.IsProcess():
		if !reload {
			// The container before this one is gone, so nobody looks.
			if err := os.RemoveAll(config); err != nil {
				return err
			}
		}
		if err := makeDir(config, 0o755); err != nil {
			return err
		}
	}
	if len(c.Files) > 0 {
		for _, f := range c.Files {
			if reload && !f.Reload {
				continue
			}
			mode := fs.FileMode(0o644)
			if f.Executable {
				mode = 0o755
			}
			at := config
			for _, sub := range strings.Split(path.Dir(f.Path), "/") {
				at = filepath.Join(at, sub)
				if err := makeDir(at, 0o755); err != nil {
					return err
				}
			}
			if err := writeFile(cmp.Or(tmp, config), filepath.Join(config, f.Path), []byte(f.Template), mode); err != nil {
				return err
			}
		}
	}
	if c.TokenFile == "" {
		return nil
	}
	uid, gid := -1, -1 // the token is root's
	if c.IsProcess() {
		// The directory stays root's. A process that runs as an account
		// reads its token, which belongs to that account, through it.
		mode := fs.FileMode(0o700)
		if c.User != "" {
			mode = 0o711
			var err error
			if uid, gid, err = accountIDs(c.User); err != nil {
				return err
			}
		}
		if err := hostDir(tokenDir, mode, !reload); err != nil {
			return err
		}
	} else if err := makeDir(tokenDir, 0o755); err != nil {
		return err
	}
	if m.token == "" {
		return nil
	}
	return writeOwned(cmp.Or(tmp, tokenDir), filepath.Join(tokenDir, path.Base(c.TokenFile)), []byte(m.token+"\n"), 0o600, uid, gid)
}

// config is the create request.
func (m *maker) config(mounts []docker.Mount, profile string) *docker.ContainerConfig {
	c := m.part.c
	meta, _ := json.Marshal(m.part.meta)
	cfg := &docker.ContainerConfig{
		Image: pinned(c.Image), User: c.User, Cmd: c.Command,
		Labels: map[string]string{labelComponent: c.Name, labelSpec: m.part.hash, labelMeta: string(meta)},
		HostConfig: docker.HostConfig{
			NetworkMode:   c.Network,
			DNS:           c.DNS,
			RestartPolicy: docker.RestartPolicy{Name: "no"},
			CapDrop:       []string{"ALL"},
			CapAdd:        c.CapAdd,
			SecurityOpt:   []string{"no-new-privileges"},
			CgroupParent:  cgroupParent(m.info),
			CgroupnsMode:  "private",
			Mounts:        mounts,
			ShmSize:       int64(c.ShmSizeMB) << 20,
			PidsLimit:     int64(c.PidsLimit),
			LogConfig:     docker.LogConfig{Type: "local", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
		},
	}
	for name, value := range c.Env {
		cfg.Env = append(cfg.Env, name+"="+value)
	}
	slices.Sort(cfg.Env)
	host := &cfg.HostConfig
	if c.Network != "host" {
		// The same name after every replacement, and one that people recognize.
		if name, err := os.Hostname(); err == nil {
			cfg.Hostname, _, _ = strings.Cut(name, ".")
		}
	}
	if c.HostPID {
		host.PidMode = "host"
	}
	if c.WritableCgroup {
		host.SecurityOpt = append(host.SecurityOpt, "writable-cgroups=true")
	}
	if c.Seccomp != "" {
		host.SecurityOpt = append(host.SecurityOpt, "seccomp="+c.Seccomp)
	}
	if profile != "" {
		host.SecurityOpt = append(host.SecurityOpt, "apparmor="+profile)
	}
	for _, d := range c.Devices {
		host.Devices = append(host.Devices, docker.Device{PathOnHost: d, PathInContainer: d, CgroupPermissions: "rwm"})
	}
	if c.GPUs && m.gpus {
		host.DeviceRequests = []docker.DeviceRequest{{Count: -1, Capabilities: [][]string{{"gpu"}}}}
	}
	for _, t := range c.Tmpfs {
		target, options, _ := strings.Cut(t, ":")
		if host.Tmpfs == nil {
			host.Tmpfs = map[string]string{}
		}
		host.Tmpfs[target] = options
	}
	return cfg
}

// cgroupParent puts containers in htc.slice, in the form the driver wants.
func cgroupParent(info docker.Info) string {
	if info.CgroupDriver == "systemd" {
		return "htc.slice"
	}
	return "/htc.slice"
}

func networkConfig(n *release.Network, hash string) *docker.NetworkConfig {
	cfg := &docker.NetworkConfig{
		Name: n.Name, Driver: n.Driver, Options: n.Options,
		Labels: map[string]string{labelNetwork: hash, labelAfter: n.After},
	}
	if n.Subnet != "" {
		cfg.IPAM = &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: n.Subnet, Gateway: n.Gateway}}}
	}
	return cfg
}

// hostHasGPU says whether the NVIDIA driver is loaded and has found a GPU.
// Without it, Docker refuses a container that asks for the GPUs. /dev is not
// looked at: htc-zygote runs with PrivateDevices.
func hostHasGPU() bool { return gpusUnder("/") }

// gpusUnder says whether root/proc/driver/nvidia/gpus lists a GPU.
func gpusUnder(root string) bool {
	gpus, _ := filepath.Glob(filepath.Join(root, "proc", "driver", "nvidia", "gpus", "*"))
	return len(gpus) > 0
}

func noProfiles(context.Context, string, string) (string, error) {
	return "", errors.New("AppArmor profiles cannot be loaded here")
}

// profilePrefixes keep a release from replacing a profile that is not its own.
var profilePrefixes = []string{"htc-", "chtc-"}

// appArmor returns a function that loads profiles with apparmor_parser and
// keeps a copy of each in dir, for unloading it later.
func appArmor(dir string) func(context.Context, string, string) (string, error) {
	return func(ctx context.Context, component, text string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := makeDir(dir, 0o700); err != nil {
			return "", err
		}
		if !parserKnowsUserns(ctx, dir) {
			text = withoutUserns(text)
		}
		file := filepath.Join(dir, component)
		if err := writeFile(dir, file, []byte(text), 0o600); err != nil {
			return "", err
		}
		out, err := appArmorParser(ctx, "--names", file)
		if err != nil {
			return "", err
		}
		name, err := profileName(out)
		if err != nil {
			return "", err
		}
		_, err = appArmorParser(ctx, "--replace", "--skip-cache", file)
		return name, err
	}
}

// usernsRule is AppArmor 4's rule for user namespaces. AppArmor 3, as in
// Ubuntu 22.04, cannot parse it, and does not restrict user namespaces.
const usernsRule = "userns,"

// parserKnowsUserns says whether this machine's apparmor_parser parses the
// rule for user namespaces. It asks once, with a profile of its own that it
// does not load.
func parserKnowsUserns(ctx context.Context, dir string) bool {
	usernsMu.Lock()
	defer usernsMu.Unlock()
	if usernsAsked {
		return usernsKnows
	}
	file := filepath.Join(dir, ".userns-probe")
	if err := writeFile(dir, file, []byte("profile htc-userns-probe {\n  "+usernsRule+"\n}\n"), 0o600); err != nil {
		return true // the profile itself then says what is wrong
	}
	defer func() { _ = os.Remove(file) }()
	_, err := appArmorParser(ctx, "--skip-kernel-load", "--skip-cache", file)
	if ctx.Err() != nil {
		return true
	}
	usernsAsked, usernsKnows = true, err == nil
	return usernsKnows
}

var (
	usernsMu    sync.Mutex
	usernsAsked bool
	usernsKnows bool
)

// withoutUserns drops the rule for user namespaces from a profile. Without
// the rule the profile allows less, never more.
func withoutUserns(text string) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		if rule := strings.TrimSpace(line); rule == usernsRule || strings.HasPrefix(rule, "userns ") && strings.HasSuffix(rule, ",") {
			continue
		}
		b.WriteString(line)
	}
	return b.String()
}

// profileName returns the one profile that the parser found.
func profileName(names string) (string, error) {
	name := ""
	for _, n := range strings.Fields(names) {
		if parent, _, ok := strings.Cut(n, "//"); ok && parent == name {
			continue // part of it
		}
		ours := slices.ContainsFunc(profilePrefixes, func(p string) bool { return strings.HasPrefix(n, p) })
		if name != "" || !ours {
			return "", fmt.Errorf("the AppArmor profile must define one profile, named %s...; it defines %s", strings.Join(profilePrefixes, "... or "), n)
		}
		name = n
	}
	if name == "" {
		return "", errors.New("the AppArmor profile defines nothing")
	}
	return name, nil
}

// appArmorParser returns the standard output; warnings go elsewhere.
func appArmorParser(ctx context.Context, args ...string) (string, error) {
	parser := "/usr/sbin/apparmor_parser"
	if _, err := os.Stat(parser); err != nil {
		parser = "/sbin/apparmor_parser"
	}
	out, err := exec.CommandContext(ctx, parser, args...).Output() //nolint:gosec // our own arguments
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return "", fmt.Errorf("apparmor_parser: %w%s", err, lastLine(string(exit.Stderr)))
	}
	return string(out), err
}
