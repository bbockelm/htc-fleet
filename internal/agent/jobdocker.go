package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/internal/agent/dockerproxy"
	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/release"
)

// jobSockets serves the Docker sockets of components with docker_jobs.
type jobSockets interface {
	Serve(component string, p *dockerproxy.Policy) (string, error)
	Served(component string) bool
	Keep(components map[string]bool)
	Close()
	HandOff(limit time.Duration) []dockerproxy.Handed
	// Recheck has the sockets ask Docker again what it is, as after the
	// connection to it was lost.
	Recheck()
}

// openJobSockets serves sockets below RUN/docker, and takes over those that
// the run before this one handed over.
func openJobSockets(cfg *Config, log *slog.Logger, handed []dockerproxy.Handed, report func(dockerproxy.Refusal)) jobSockets {
	m := dockerproxy.New(DockerSocket, filepath.Join(cfg.runDir, "docker"), log, report)
	m.Inherit(handed)
	m.UseServiceManager(handed)
	return m
}

// refusedJob notes a request for a job's container that was refused.
func (a *Agent) refusedJob(r dockerproxy.Refusal) {
	a.log.Warn("refused a request for a job's container", "component", r.Component, "request", r.Request,
		"reason", r.Reason, "repeats", r.Repeats)
	a.trail.record(auditJobsRefused, audit.AppEvent{Subject: r.Component, Reason: r.Reason, Outcome: "failure",
		Details: map[string]any{"Request": r.Request, "Repeats": int64(r.Repeats)}})
}

// jobsDocker is the first version of Docker that serves sockets for jobs: it
// mounts a path within a volume, as the socket asks for each bind of a job's
// container.
const jobsDocker = 26

// noDockerJobs is the problem of a component that was made without its
// socket for jobs, as Docker was too old. HTCondor in it finds no Docker, and
// runs no jobs that need it.
const noDockerJobs = "Docker jobs need Docker 26 or later"

// dockerJobs reports whether Docker can serve the socket for jobs.
func (m *maker) dockerJobs() bool { return m.info.AtLeast(jobsDocker) }

// bindVolumes makes the local volume of each of the policy's binds, which
// the containers of jobs mount through the component's socket, and removes
// the component's others. A volume that is there is used if it is as it
// would be made; one that is not is made again, unless a container uses it.
func (m *maker) bindVolumes(ctx context.Context, p *dockerproxy.Policy) error {
	label := m.part.c.JobLabel
	keep := map[string]bool{}
	for _, b := range p.Binds {
		keep[b.Volume] = true
		if err := plainDir(b.Path); err != nil {
			return err
		}
		want := docker.Volume{Name: b.Volume, Driver: "local", Options: dockerproxy.BindVolumeOptions(b.Path),
			Labels: map[string]string{labelVolume: b.Volume, labelBind: label}}
		v, err := m.docker.CreateVolume(ctx, want)
		if err != nil {
			return err
		}
		if v.Labels[labelVolume] == "" || v.Labels[labelBind] == "" {
			return fmt.Errorf("another volume in Docker is named %s, and was not made by htc-zygote for jobs; "+
				"remove it with: docker volume rm %s", b.Volume, b.Volume)
		}
		if sameVolume(v, want) {
			continue
		}
		err = m.docker.RemoveVolume(ctx, b.Volume)
		if docker.IsConflict(err) {
			return fmt.Errorf("the volume %s of %s was made otherwise, and containers still use it", b.Volume, b.Path)
		}
		if err != nil {
			return err
		}
		if v, err = m.docker.CreateVolume(ctx, want); err != nil {
			return err
		}
		if !sameVolume(v, want) {
			return fmt.Errorf("Docker made the volume %s otherwise than asked", b.Volume) //nolint:staticcheck // a name
		}
	}
	return removeBindVolumes(ctx, m.docker, label, keep)
}

// plainDir checks that the path of a bind, as far as it exists, is a
// directory that no symbolic link leads to: Docker looks the path up again
// each time a job mounts the volume after none did.
func plainDir(p string) error {
	dir := "/"
	for _, name := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		dir = path.Join(dir, name)
		fi, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("the bind %s for jobs goes through the symbolic link %s", p, dir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
	}
	return nil
}

// sameVolume reports whether a volume was made as want says.
func sameVolume(v, want docker.Volume) bool {
	return cmp.Or(v.Driver, "local") == cmp.Or(want.Driver, "local") && maps.Equal(v.Options, want.Options) &&
		v.Labels[labelBind] == want.Labels[labelBind]
}

// removeBindVolumes removes the volumes of the binds of the jobs that have a
// job label, but for those in keep. One that a container still uses is
// left, with an error unless keep is set.
func removeBindVolumes(ctx context.Context, d dockerAPI, label string, keep map[string]bool) error {
	list, err := d.Volumes(ctx, labelBind+"="+label)
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range list {
		if keep[v.Name] || v.Labels[labelBind] != label {
			continue
		}
		if err := d.RemoveVolume(ctx, v.Name); err != nil && (keep == nil || !docker.IsConflict(err)) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// jobPolicy is what the component's jobs may have on this machine.
func (m *maker) jobPolicy(profile string) (*dockerproxy.Policy, error) {
	c := m.part.c
	p, err := dockerproxy.ForComponent(c, pinned(c.Image), m.gpus, profile)
	if err != nil {
		return nil, err
	}
	for _, l := range m.jobLabels {
		p.JobLabels = addOnce(p.JobLabels, l)
	}
	p.Reserved = m.reserved
	return p, nil
}

// jobLabelsAndNames are the job labels of the components that may have
// containers here, and the names of the components and their containers.
func (e *engine) jobLabelsAndNames() (labels, names []string) {
	labels = e.store.get().JobLabels
	if g := e.goal.plan; g != nil {
		for _, c := range g.rel.Components {
			if c.JobLabel != "" {
				labels = addOnce(labels, c.JobLabel)
			}
			names = append(names, c.Name, e.cfg.containerPrefix+c.Name)
		}
	}
	slices.Sort(labels)
	slices.Sort(names)
	return labels, slices.Compact(names)
}

// serveJobs serves the socket of each container of a component that has
// one, with the policy that the agent noted when it made the container, and
// closes the sockets of components that have neither a container nor one on
// its way. It forgets the policies of containers that are gone.
func (e *engine) serveJobs(boxes []*box) {
	starting := func(name string) bool { w := e.busy[name]; return w != nil && w.what == "start" }
	made := func(j JobSocket) bool {
		return slices.ContainsFunc(boxes, func(b *box) bool { return b.name == j.Component && b.spec == j.Spec })
	}
	keep := map[string]bool{}
	sockets := e.store.get().JobSockets
	for _, j := range sockets {
		if j.Policy == nil || !made(j) {
			continue
		}
		keep[j.Component] = true
		if e.jobs.Served(j.Component) {
			continue // the maker's policy is the newer
		}
		if _, err := e.jobs.Serve(j.Component, j.Policy); err != nil {
			e.log.Error("could not serve the Docker socket of a component", "component", j.Component, "error", err)
		}
	}
	for name := range e.busy {
		if starting(name) {
			keep[name] = true
		}
	}
	e.jobs.Keep(keep)
	gone := func(j JobSocket) bool { return j.Policy == nil || !made(j) && !starting(j.Component) }
	if slices.ContainsFunc(sockets, gone) {
		if err := e.store.update(func(s *State) { s.JobSockets = slices.DeleteFunc(s.JobSockets, gone) }); err != nil {
			e.log.Error("could not forget the policy of a Docker socket", "error", err)
		}
	}
}

// noteJobSocket keeps the policy of the component's socket for the
// container that is made from now on, to serve it again after a restart.
func (m *maker) noteJobSocket(p *dockerproxy.Policy) error {
	c := m.part.c
	return m.store.update(func(s *State) {
		s.JobSockets = slices.DeleteFunc(s.JobSockets, func(j JobSocket) bool { return j.Component == c.Name && j.Spec == m.part.hash })
		s.JobSockets = append(s.JobSockets, JobSocket{Component: c.Name, Spec: m.part.hash, Policy: p})
	})
}

// isJob reports whether a container has one of the job labels that are
// KEY=VALUE, as the socket for jobs gives every job's container. A label
// that is a KEY alone may be on a component's own container too.
func isJob(labels map[string]string, jobLabels []string) bool {
	for _, l := range jobLabels {
		k, v, ok := strings.Cut(l, "=")
		if got, has := labels[k]; ok && has && got == v {
			return true
		}
	}
	return false
}

// componentContainers lists the containers of components. One with a job
// label of KEY=VALUE is a job's, whatever else its labels say, as Docker
// gives a container the labels of its image; one whose name is not a
// component's is left out too, as names make paths.
func componentContainers(ctx context.Context, d dockerAPI, jobLabels []string, log *slog.Logger) ([]docker.Container, error) {
	list, err := d.Containers(ctx, labelComponent)
	var out []docker.Container
	for _, c := range list {
		name := c.Labels[labelComponent]
		switch {
		case isJob(c.Labels, jobLabels):
			log.Debug("a job's container has the label of a component", "container", c.ID, "component", name)
		case !release.ValidName(name):
			log.Debug("a container has the label of a component with a name that no component can have", "container", c.ID)
		default:
			out = append(out, c)
		}
	}
	return out, err
}

// jobsMount is where a component's container sees the directory of its
// socket.
var jobsMount = path.Dir(release.DockerJobsSocket)

// HandOffDocker stops serving the Docker sockets of components, after Run
// returned, and returns them and their streams for the next run.
func (a *Agent) HandOffDocker(limit time.Duration) []dockerproxy.Handed {
	return a.engine.jobs.HandOff(limit)
}
