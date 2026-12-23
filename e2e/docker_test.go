//go:build e2e

package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// agentHost is this machine's Docker with an agent of its own. The agent runs in
// a container, so that the directories it shares with its components are where
// Docker looks for them, also when that is a virtual machine.
type agentHost struct {
	t           *testing.T
	s           *service
	reg         *registry
	app, ctl    string // the containers of the component and of the agent
	runDir, dir string
}

func newAgentHost(t *testing.T) *agentHost {
	t.Helper()
	// As on a real host: /run is noexec.
	h := &agentHost{t: t, s: newService(t), reg: newRegistry(t), app: run + "-app", ctl: run + "-agent", runDir: "/run/" + run, dir: "/var/lib/" + run}
	docker(t, append(append([]string{"create", "--name", h.ctl}, addHost(t, "bridge")...),
		"-v", "/var/run/docker.sock:/run/docker.sock", "-v", h.dir+":"+h.dir, "-v", h.runDir+":"+h.runDir, "-e", "SSL_CERT_FILE=/ca.pem",
		"busybox:1.37", "/htc-zygote", "run", "-config", h.dir+"/etc/config.json")...)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := tryDocker(t, "logs", "--tail", "100", h.ctl)
			t.Log(logs)
		}
		_, _ = tryDocker(t, "kill", h.ctl)
		for _, filter := range []string{"label=" + run + "-job", "name=" + h.app, "name=" + run + "-owner"} {
			if ids, _ := tryDocker(t, "ps", "-aq", "--filter", filter); ids != "" {
				_, _ = tryDocker(t, append([]string{"rm", "-fv"}, strings.Fields(ids)...)...)
			}
		}
		_, _ = tryDocker(t, "rm", "-fv", h.ctl)
		_, _ = tryDocker(t, "network", "rm", run+"-jobs")
		_, _ = tryDocker(t, "volume", "rm", run+"-data", run+"-theirs")
		_, _ = tryDocker(t, "run", "--rm", "--name", run+"-clean", "-v", "/run:/r", "-v", "/var/lib:/l", "busybox:1.37", "rm", "-rf", "/r/"+run, "/l/"+run)
		for _, ref := range h.reg.ref {
			_, _ = tryDocker(t, "rmi", ref)
		}
	})
	copyIn := func(data []byte, path string) {
		t.Helper()
		// A container that has never run cannot take a file through exec.
		cmd := newLimited(t, commandLimit, "docker", "cp", "-", h.ctl+":/")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if err := writeTar(stdin, path, data); err != nil {
			t.Fatal(err)
		}
		if err := cmd.wait(); err != nil {
			t.Fatalf("docker cp %s: %v", path, err)
		}
	}
	// Directories and names of this test's own, which are fixed in a real build.
	const agent = "github.com/htcondor/htc-fleet/internal/agent."
	copyIn(build(t, "v1", goarch, agent+"stateDir="+h.dir+"/state", agent+"runDir="+h.runDir, agent+"containerPrefix="+run+"-"), "htc-zygote")
	copyIn(h.s.ca, "ca.pem")
	address, _, _ := strings.Cut(h.reg.ref["1"], "/")
	config := fmt.Sprintf(`{"service": %q, "release_keys": [%q], "allow": {"images": ["%[3]s/%[4]s/"], "docker_socket": true, "docker_jobs": true,
		"capabilities": ["CHOWN"], "binds": [{"path": "%[5]s/host"}]}}`, h.s.URL, h.s.pub, address, run, h.runDir)
	out, err := runDocker(t, commandLimit, config, "run", "--rm", "-i", "--name", run+"-setup", "-v", h.dir+":"+h.dir, "busybox:1.37",
		"sh", "-c", "mkdir -p "+h.dir+"/etc && cat > "+h.dir+"/etc/config.json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	docker(t, "start", h.ctl)
	return h
}

func (h *agentHost) zygote(args ...string) (string, error) {
	return tryDocker(h.t, append([]string{"exec", h.ctl, "/htc-zygote", args[0], "-config", h.dir + "/etc/config.json"}, args[1:]...)...)
}

// pausedHere says whether the agent answers, at its control socket, that the
// owner paused it.
func (h *agentHost) pausedHere() bool {
	out, err := h.zygote("status", "-json")
	at := strings.Index(out, "{") // after any warnings
	if err != nil || at < 0 {
		return false
	}
	var o struct {
		Status api.Status `json:"status"`
	}
	return json.Unmarshal([]byte(out[at:]), &o) == nil && o.Status.OwnerPaused
}

func (h *agentHost) container() string {
	h.t.Helper()
	return docker(h.t, "ps", "-q", "--no-trunc", "--filter", "name=^"+h.app+"$")
}

func (h *agentHost) inApp(cmd ...string) string {
	h.t.Helper()
	return docker(h.t, append([]string{"exec", h.app}, cmd...)...)
}

func (h *agentHost) version() string {
	v, _ := tryDocker(h.t, "exec", h.app, "printenv", "VERSION")
	return v
}

// runs returns a condition: this version runs.
func (h *agentHost) runs(version string) func() bool {
	return func() bool { return h.version() == version }
}

func (h *agentHost) job() string {
	return docker(h.t, "run", "-d", "--label", run+"-job=1", "busybox:1.37", "sleep", "3600")
}

func (h *agentHost) exists(id string) bool {
	_, err := tryDocker(h.t, "inspect", id)
	return err == nil
}

// gone returns a condition: the object is not there.
func (h *agentHost) gone(id string) func() bool {
	return func() bool { return !h.exists(id) }
}

// empty returns a condition: neither the component nor the job is there.
func (h *agentHost) empty(job string) func() bool {
	return func() bool { return h.container() == "" && !h.exists(job) }
}

func (h *agentHost) status() api.Status {
	if st := h.s.Status(); st != nil {
		return *st
	}
	return api.Status{}
}

// settled returns a condition: the instructions are in effect.
func (h *agentHost) settled(generation string) func() bool {
	return func() bool { st := h.status(); return st.Generation == generation && st.Refused == "" }
}

func (h *agentHost) rel(version string) *release.Release {
	def := "1"
	return &release.Release{
		Format: release.Format, Name: "test", Version: version,
		Variables: map[string]release.Variable{"cores": {Type: "int", Default: &def}, "who": {Type: "string", Default: &def}},
		Networks:  []release.Network{{Name: run + "-jobs", Driver: "bridge"}},
		Components: []release.Component{{
			Name: "app", Image: h.reg.ref[version], Network: run + "-jobs", Env: map[string]string{"WHO": "{{who}}"},
			CapAdd: []string{"CHOWN"}, DockerSocket: true, JobLabel: run + "-job", ShmSizeMB: 8, PidsLimit: 100, Tmpfs: []string{"/scratch:size=1m"},
			Mounts: []release.Mount{
				{Type: "bind", Source: h.runDir + "/host", Target: "/host", ReadOnly: true},
				{Type: "volume", Source: run + "-data", Target: "/data"},
			},
			ConfigDir: "/config", TokenFile: "/token/pool", Reload: []string{"reload"},
			Files: []release.File{
				{Path: "app.conf", Template: "CORES = {{cores}}\n", Reload: true},
				{Path: "bin/hello", Template: "#!/bin/sh\necho hello\n", Executable: true},
			},
			Drain: []string{"drain"}, Idle: []string{"idle"}, DrainLimitSeconds: 600, StopTimeoutSeconds: 5,
		}},
	}
}

func (h *agentHost) want(r *release.Release, values map[string]string) string {
	h.t.Helper()
	return h.s.Want(api.Desired{Release: h.s.signed(h.t, r), Values: values})
}

func TestDocker(t *testing.T) {
	h := newAgentHost(t)

	// Things of the owner's, which nothing may touch.
	owner := docker(t, "run", "-d", "--name", run+"-owner", "--label", "theirs=1", "-v", run+"-theirs:/data", "busybox:1.37", "sleep", "7200")

	// Enroll.
	h.s.PoolTokens(func() *api.PoolToken { return &api.PoolToken{Token: "pool-secret", Expires: time.Now().Add(time.Hour)} })
	g := h.want(h.rel("1"), nil)
	eventually(t, "answer from the agent", func() bool { out, _ := h.zygote("status"); return strings.Contains(out, "Not enrolled yet") })
	enroll(t, h.s, "exec", h.ctl, "/htc-zygote", "enroll", "-config", h.dir+"/etc/config.json")

	h.checkRunning(t, g)
	h.checkReload(t)
	h.checkCrashes(t)
	h.checkUpgrade(t)
	h.checkSent(t)
	h.checkEndorsed(t)
	h.checkRefusals(t)
	h.checkPause(t)
	h.checkDockerJobs(t)
	h.checkRevocation(t)

	if out, err := h.zygote("remove", "-yes", "-keep-settings"); err != nil {
		t.Logf("remove ended with the agent: %v\n%s", err, out) // the agent was the container's main process
	}
	eventually(t, "network removed", h.gone(run+"-jobs"))
	if docker(t, "inspect", "--format", "{{.State.Running}}", owner) != "true" || !h.exists(run+"-theirs") {
		t.Error("the owner's container or volume was touched")
	}
}

func (h *agentHost) checkRunning(t *testing.T, g string) {
	t.Helper()
	eventually(t, "version 1", h.runs("1"))
	var d struct {
		HostConfig struct {
			CgroupParent, NetworkMode string
			CapDrop, CapAdd           []string
			SecurityOpt               []string
			RestartPolicy             struct{ Name string }
			PidsLimit, ShmSize        int64
		}
	}
	if err := json.Unmarshal([]byte(docker(t, "inspect", "--format", "{{json .}}", h.app)), &d); err != nil {
		t.Fatal(err)
	}
	if h := d.HostConfig; !strings.Contains(h.CgroupParent, "htc.slice") || h.CapDrop[0] != "ALL" || h.SecurityOpt[0] != "no-new-privileges" ||
		h.RestartPolicy.Name != "no" || h.PidsLimit != 100 || h.ShmSize != 8<<20 || h.NetworkMode != run+"-jobs" {
		t.Errorf("made with %+v", h)
	}
	for cmd, want := range map[string]string{
		"cat /config/app.conf":                        "CORES = 1",
		"/config/bin/hello":                           "hello",
		"cat /token/pool; stat -c %u:%a /token/pool":  "pool-secret\n0:600",
		"cat /host/owner":                             "OwnerPaused = False\nNetworkMetered = False",
		"echo $WHO":                                   "1",
		"test -S /var/run/docker.sock && echo there":  "there",
		"touch /config/x 2>/dev/null || echo refused": "refused",
		"touch /token/x 2>/dev/null || echo refused":  "refused",
		"touch /data/x /scratch/x && echo written":    "written",
		"grep NoNewPrivs /proc/self/status":           "NoNewPrivs:\t1",
		"grep CapEff /proc/self/status":               "CapEff:\t0000000000000001",
	} {
		if got := h.inApp("sh", "-c", cmd); got != want {
			t.Errorf("%s: got %q, want %q", cmd, got, want)
		}
	}
	eventually(t, "version 1 in effect", h.settled(g))
	if out, err := h.zygote("status"); err != nil || !strings.Contains(out, "Running test 1.") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := h.zygote("logs", "app"); err != nil || !strings.Contains(out, "serving") {
		t.Errorf("%v\n%s", err, out)
	}
}

func (h *agentHost) checkReload(t *testing.T) {
	t.Helper()
	first := h.container()
	g := h.want(h.rel("1"), map[string]string{"cores": "4"})
	eventually(t, "new setting in effect", h.settled(g))
	if got := h.inApp("cat", "/tmp/reloads"); got != "CORES = 4" || h.container() != first {
		t.Errorf("reloaded %q, same container %t", got, h.container() == first)
	}
}

func (h *agentHost) checkCrashes(t *testing.T) {
	t.Helper()
	first, j := h.container(), h.job()

	// The agent crashes: the component and its job do not notice.
	docker(t, "kill", h.ctl)
	docker(t, "start", h.ctl)
	time.Sleep(5 * time.Second) // time to do wrong
	if h.container() != first || !h.exists(j) {
		t.Error("a crash of the agent was noticed")
	}

	// The component crashes: its job goes, and it comes back.
	docker(t, "kill", first)
	eventually(t, "orphan removed", h.gone(j))
	eventually(t, "version 1 again", h.runs("1"))

	// Both crash.
	j = h.job()
	docker(t, "kill", h.ctl)
	docker(t, "kill", h.app)
	if !h.exists(j) {
		t.Error("the job was expected to survive its launcher")
	}
	docker(t, "start", h.ctl)
	eventually(t, "orphan removed", h.gone(j))
	eventually(t, "version 1 again", h.runs("1"))
}

func (h *agentHost) checkUpgrade(t *testing.T) {
	t.Helper()
	docker(t, "exec", h.ctl, "touch", h.runDir+"/host/busy")
	old := h.container()
	g := h.want(h.rel("2"), nil)
	eventually(t, "draining", func() bool { _, err := tryDocker(t, "exec", h.app, "test", "-e", "/tmp/drained"); return err == nil })
	time.Sleep(10 * time.Second) // time to do wrong
	if h.container() != old {
		t.Error("replaced before it was idle")
	}
	docker(t, "exec", h.ctl, "rm", h.runDir+"/host/busy")
	eventually(t, "version 2", h.runs("2"))
	eventually(t, "version 2 in effect", h.settled(g))
	eventually(t, "old image removed", h.gone(h.reg.ref["1"]))
}

// checkSent checks that the service has every line and every event once, after
// both the agent and the component have crashed and been replaced.
func (h *agentHost) checkSent(t *testing.T) {
	t.Helper()
	docker(t, "exec", h.app, "true")
	eventually(t, "audit trail", func() bool {
		return count(h.s.events(t), "component.altered app : a command was run in it: true") == 1
	})
	events := h.s.events(t)
	starts := count(events, "component.started app")
	if starts != 4 || count(events, "agent.started") != 3 || count(events, "component.altered app : it was stopped or sent a signal") == 0 ||
		count(events, "component.removed") != 0 || count(events, "lost") != 0 {
		t.Errorf("the audit trail has\n  %s", strings.Join(events, "\n  "))
	}
	eventually(t, "logs", func() bool { return count(h.s.log("app"), "serving") >= starts })
	if app := h.s.log("app"); count(app, "serving [removed]") != starts || count(app, "last words") != 1 || len(app) != starts+1 {
		t.Errorf("the component's log is\n  %s", strings.Join(app, "\n  "))
	}
	if own := h.s.log("agent"); count(own, "htc-zygote started") != 3 || count(own, "starting") == 0 {
		t.Errorf("the agent's log is\n  %s", strings.Join(own, "\n  "))
	}
	got := h.s.Received()
	t.Logf("%d records and %d lines in %d batches", len(got.Audit), len(got.Logs["app"])+len(got.Logs["agent"]), got.Batches)
}

// checkEndorsed sends version 2 signed by a key of the fleet's: refused
// alone, taken with an endorsement by the service's key, and still taken
// after the agent restarts without being sent the endorsement again.
func (h *agentHost) checkEndorsed(t *testing.T) {
	t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signed := func(r *release.Release) *release.Envelope {
		e, err := release.Sign(r, key)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	now := time.Now().UTC().Truncate(time.Second)
	endorsement, err := release.SignEndorsement(&release.Endorsement{
		Format: release.EndorsementFormat, Key: release.FormatPublicKey(key.PublicKey()), Names: []string{"test"},
		Fleets: []string{h.s.URL}, Issued: now.Add(-time.Minute), Expires: now.Add(24 * time.Hour), Note: "e2e",
	}, h.s.key)
	if err != nil {
		t.Fatal(err)
	}
	refused := h.s.Want(api.Desired{Release: signed(h.rel("2"))})
	eventually(t, "refusal without the endorsement", func() bool {
		st := h.status()
		return strings.Contains(st.Refused, "not signed by a trusted key") && st.Generation != refused
	})
	g := h.s.Want(api.Desired{Release: signed(h.rel("2")), Endorsements: []*release.Envelope{endorsement}})
	eventually(t, "the release of the endorsed key", h.settled(g))
	if h.version() != "2" {
		t.Errorf("runs version %s", h.version())
	}
	out, err := h.zygote("status")
	if err != nil || !strings.Contains(out, "endorsed by "+release.KeyID(h.s.key.PublicKey())) || !strings.Contains(out, "releases named test until") {
		t.Errorf("%v\n%s", err, out)
	}
	docker(t, "kill", h.ctl)
	docker(t, "start", h.ctl)
	g = h.s.Want(api.Desired{Release: signed(h.rel("2")), Values: map[string]string{"cores": "2"}})
	eventually(t, "the endorsement kept", h.settled(g))
	g = h.want(h.rel("2"), nil)
	eventually(t, "version 2 of the service's key", h.settled(g))
}

// checkRefusals sends a release that does not work, and one that the policy
// does not allow.
func (h *agentHost) checkRefusals(t *testing.T) {
	t.Helper()
	h.want(h.rel("bad"), nil)
	eventually(t, "rollback", func() bool { return h.status().RolledBack && h.version() == "2" })
	if st := h.status(); !strings.Contains(st.Refused, "exited with status 7: bad setting") {
		t.Errorf("refused: %s", st.Refused)
	}

	r := h.rel("2")
	r.Components[0].HostPID = true
	h.want(r, nil)
	eventually(t, "refusal", func() bool { return strings.Contains(h.status().Refused, "processes is not allowed") })
	if h.version() != "2" {
		t.Error("a refused release stopped what was running")
	}
}

func (h *agentHost) checkPause(t *testing.T) {
	t.Helper()
	j := h.job()
	docker(t, "exec", h.ctl, "touch", h.runDir+"/host/busy")
	if out, err := h.zygote("pause"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := h.inApp("cat", "/host/owner"); got != "OwnerPaused = True\nNetworkMetered = False" {
		t.Errorf("owner file: %s", got)
	}
	eventually(t, "pause", h.empty(j))
	docker(t, "kill", h.ctl)
	docker(t, "start", h.ctl)
	// The service may still have the report from before the restart: the
	// agent itself must answer that it is paused.
	eventually(t, "the restarted agent paused", h.pausedHere)
	eventually(t, "report of the pause", func() bool { return h.status().OwnerPaused })
	if h.container() != "" {
		t.Error("the pause did not survive")
	}
	if out, err := h.zygote("resume"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	eventually(t, "version 2 again", h.runs("2"))
}

// checkDockerJobs gives the component a socket of its own for its jobs, and
// uses it as the component's launcher of jobs would, across a reload and a
// crash of the agent.
func (h *agentHost) checkDockerJobs(t *testing.T) {
	t.Helper()
	docker(t, "exec", h.ctl, "rm", "-f", h.runDir+"/host/busy")
	address, _, _ := strings.Cut(h.reg.ref["2"], "/")
	r := h.rel("2")
	c := &r.Components[0]
	c.DockerSocket, c.JobLabel = false, run+"-job=1"
	c.DockerJobs = &release.DockerJobs{Images: []string{address + "/" + run + "/"}, Networks: []string{"none"}, MinUID: 1000}
	g := h.want(r, nil)
	eventually(t, "the socket for jobs", func() bool {
		out, err := tryDocker(t, "exec", h.app, "sh", "-c", "test -S /run/htc-zygote-docker/docker.sock && echo $DOCKER_HOST")
		return err == nil && out == "unix:///run/htc-zygote-docker/docker.sock"
	})
	eventually(t, "the socket for jobs in effect", h.settled(g))
	if _, err := tryDocker(t, "exec", h.app, "test", "-e", "/var/run/docker.sock"); err == nil {
		t.Error("the component still has the host's socket")
	}

	// The launcher of jobs: the docker command, on the component's socket.
	client := run + "-client"
	docker(t, "run", "-d", "--name", client, "-v", h.runDir+"/docker/app:/s", "-e", "DOCKER_HOST=unix:///s/docker.sock",
		"--entrypoint", "sleep", "docker:28-cli", "3600")
	t.Cleanup(func() { _, _ = tryDocker(t, "rm", "-f", client) })
	jobArgs := []string{"--user", "1000:1000", "--network", "none", "--pids-limit", "50", h.reg.ref["2"]}
	launch := func(args ...string) (string, error) {
		return tryDocker(t, append([]string{"exec", client, "docker"}, args...)...)
	}
	if out, err := launch(append([]string{"run", "--rm"}, append(jobArgs, "echo", "made")...)...); err != nil || out != "made" {
		t.Errorf("a job's container: %v\n%s", err, out)
	}
	id, err := launch(append([]string{"run", "-d"}, append(jobArgs, "sleep", "600")...)...)
	if err != nil {
		t.Fatalf("a job's container: %v\n%s", err, id)
	}
	if out, err := launch("exec", id, "echo", "inside"); err != nil || out != "inside" {
		t.Errorf("exec: %v\n%s", err, out)
	}
	if got := docker(t, "inspect", "--format", `{{index .Config.Labels "`+run+`-job"}} {{.HostConfig.CapDrop}} {{.HostConfig.SecurityOpt}}`, id); got != "1 [ALL] [no-new-privileges]" {
		t.Errorf("the job's container was made with %s", got)
	}
	for _, args := range [][]string{
		append([]string{"create", "--privileged"}, jobArgs...),
		append([]string{"create", "-v", "/:/host"}, jobArgs...),
		{"create", "--user", "1000:1000", "--network", "host", "--pids-limit", "50", h.reg.ref["2"]},
		{"create", "--user", "1000:1000", "--network", "none", "--pids-limit", "50", "busybox:1.37"},
	} {
		if out, err := launch(args...); err == nil || !strings.Contains(out, "htc-zygote") {
			t.Errorf("docker %s was not refused: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	for _, name := range []string{run + "-owner", h.app, h.ctl} {
		if out, err := launch("kill", name); err == nil || !strings.Contains(out, "No such container") {
			t.Errorf("kill %s: %v\n%s", name, err, out)
		}
	}
	if out, _ := launch("ps", "-a", "--format", "{{.Names}}"); strings.Contains(out, run+"-owner") || strings.Contains(out, h.app) {
		t.Errorf("containers that are not jobs' are listed:\n%s", out)
	}
	eventually(t, "the refusals in the audit trail", func() bool { return count(h.s.events(t), "jobs.refused app") >= 4 })

	// A job that runs while the agent starts again, as for an update, and
	// one that starts after the agent crashed.
	waiting := newLimited(t, commandLimit, "docker", append([]string{"exec", client, "docker", "run", "--rm"},
		append(jobArgs, "sh", "-c", "sleep 15; echo survived")...)...)
	var out strings.Builder
	waiting.Stdout, waiting.Stderr = &out, &out
	if err := waiting.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second) // under way
	docker(t, "kill", "--signal", "HUP", h.ctl)
	if err := waiting.wait(); err != nil || strings.TrimSpace(out.String()) != "survived" {
		t.Errorf("a job across a reload: %v\n%s", err, out.String())
	}
	docker(t, "kill", h.ctl)
	docker(t, "start", h.ctl)
	eventually(t, "the socket after a crash", func() bool {
		out, err := launch(append([]string{"run", "--rm"}, append(jobArgs, "echo", "again")...)...)
		return err == nil && out == "again"
	})
	if !h.exists(id) {
		t.Error("the job's container did not outlive the agent")
	}
}

func (h *agentHost) checkRevocation(t *testing.T) {
	t.Helper()
	j := h.job()
	h.s.Revoke(true)
	eventually(t, "end after revocation", h.empty(j))
	if out, _ := tryDocker(t, "exec", h.ctl, "sh", "-c", "grep -r pool-secret "+h.dir+" "+h.runDir+" 2>/dev/null"); out != "" {
		t.Errorf("the pool token is still there: %s", out)
	}
	if count(h.s.events(t), "host.revoked") != 0 {
		t.Error("the machine sent something after it was removed")
	}
	h.s.Revoke(false)
	eventually(t, "the rest of the audit trail", func() bool { return count(h.s.events(t), "host.enrolled") == 2 })
	if n := count(h.s.events(t), "host.revoked"); n != 1 {
		t.Errorf("the removal was recorded %d times", n)
	}
}

// enroll runs docker with these arguments, to enroll, and approves the code
// that it shows. A retry fails the test at once, as the test service is always
// there.
func enroll(t *testing.T, s *service, args ...string) {
	t.Helper()
	cmd := newLimited(t, commandLimit, "docker", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	code, approved, problem := "", false, ""
	stop := func(why string) {
		if problem == "" {
			problem = why
			cmd.cancel()
		}
	}
	for lines := bufio.NewScanner(stdout); lines.Scan(); {
		line := strings.TrimSpace(lines.Text())
		text.WriteString(line + "\n")
		if _, query, ok := strings.Cut(line, "?user_code="); ok {
			if code, err = url.QueryUnescape(query); err != nil {
				t.Error(err)
			}
		}
		// It is also there for the person to compare.
		if code != "" && line == code {
			approved = true
			if err := s.Decide(code, true); err != nil {
				t.Error(err)
			}
		}
		switch {
		case strings.HasPrefix(line, "Waiting.") && !approved:
			stop("the code is not shown as the address has it")
		case strings.HasSuffix(line, "Trying again."):
			stop("enrollment ran into a problem: " + line)
		}
	}
	err = cmd.wait()
	t.Logf("shown at the terminal:\n%s", text.String())
	switch {
	case problem != "":
		t.Fatal(problem)
	case err != nil || !strings.Contains(text.String(), "This machine is enrolled."):
		t.Fatalf("not enrolled: docker %s: %v", strings.Join(args, " "), err)
	}
}
