package agent

import (
	"encoding/json"
	"log/slog"
	"path"
	"path/filepath"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/internal/agent/dockerproxy"
	"github.com/bbockelm/htc-fleet/release"
)

// labelJobs is on the container of a component with docker_jobs: what its
// jobs may have, as JSON. Its socket is served by that after a restart.
const labelJobs = labelPrefix + ".jobs"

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
	return dockerproxy.ForComponent(c, pinned(c.Image), m.gpus, profile, m.info.CgroupDriver == "systemd")
}

// serveJobs serves the socket of each container that has one, as the label
// of the container says, and closes the sockets of components that have
// neither a container nor one on its way.
func (e *engine) serveJobs(boxes []*box) {
	keep := map[string]bool{}
	for _, b := range boxes {
		raw := b.Labels[labelJobs]
		if raw == "" {
			continue
		}
		keep[b.name] = true
		if e.jobs.Served(b.name) {
			continue // the maker's policy is the newer
		}
		var p dockerproxy.Policy
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			e.log.Error("a container's label cannot be read", "component", b.name, "error", err)
			continue
		}
		if _, err := e.jobs.Serve(b.name, &p); err != nil {
			e.log.Error("could not serve the Docker socket of a component", "component", b.name, "error", err)
		}
	}
	for name, w := range e.busy {
		if w.what == "start" {
			keep[name] = true
		}
	}
	e.jobs.Keep(keep)
}

// jobsMount is where a component's container sees the directory of its
// socket.
var jobsMount = path.Dir(release.DockerJobsSocket)

// HandOffDocker stops serving the Docker sockets of components, after Run
// returned, and returns them and their streams for the next run.
func (a *Agent) HandOffDocker(limit time.Duration) []dockerproxy.Handed {
	return a.engine.jobs.HandOff(limit)
}
