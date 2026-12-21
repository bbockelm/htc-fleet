package agent

import (
	"context"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/internal/agent/dockerproxy"
	"github.com/bbockelm/htc-fleet/internal/docker"
	"github.com/bbockelm/htc-fleet/release"
)

// jobSockets serves the Docker sockets of components with docker_jobs.
type jobSockets interface {
	Serve(component string, p *dockerproxy.Policy) (string, error)
	Served(component string) bool
	Keep(components map[string]bool)
	Close()
	HandOff(limit time.Duration) []dockerproxy.Handed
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
