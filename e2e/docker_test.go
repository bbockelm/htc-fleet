//go:build e2e

package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/release"
)

// The agent runs in a container, so that the directories it shares with its
// components are where Docker looks for them, also when that is a virtual
// machine.
func TestDocker(t *testing.T) {
	s := newService(t)
	reg := newRegistry(t)
	app, ctl := run+"-app", run+"-agent"
	// As on a real host: /run is noexec.
	runDir, dir := "/run/"+run, "/var/lib/"+run

	docker(t, append(append([]string{"create", "--name", ctl}, addHost()...),
		"-v", "/var/run/docker.sock:/run/docker.sock", "-v", dir+":"+dir, "-v", runDir+":"+runDir, "-e", "SSL_CERT_FILE=/ca.pem",
		"busybox:1.37", "/htc-zygote", "run", "-config", dir+"/etc/config.json")...)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := tryDocker(t, "logs", "--tail", "100", ctl)
			t.Log(logs)
		}
		_, _ = tryDocker(t, "kill", ctl)
		for _, filter := range []string{"label=" + run + "-job", "name=" + app, "name=" + run + "-owner"} {
			if ids, _ := tryDocker(t, "ps", "-aq", "--filter", filter); ids != "" {
				_, _ = tryDocker(t, append([]string{"rm", "-fv"}, strings.Fields(ids)...)...)
			}
		}
		_, _ = tryDocker(t, "rm", "-fv", ctl)
		_, _ = tryDocker(t, "network", "rm", run+"-jobs")
		_, _ = tryDocker(t, "volume", "rm", run+"-data", run+"-theirs")
		_, _ = tryDocker(t, "run", "--rm", "--name", run+"-clean", "-v", "/run:/r", "-v", "/var/lib:/l", "busybox:1.37", "rm", "-rf", "/r/"+run, "/l/"+run)
		for _, ref := range reg.ref {
			_, _ = tryDocker(t, "rmi", ref)
		}
	})
	copyIn := func(data []byte, path string) {
		t.Helper()
		// A container that has never run cannot take a file through exec.
		cmd := exec.CommandContext(t.Context(), "docker", "cp", "-", ctl+":/")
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
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	copyIn(build(t, "v1", goarch), "htc-zygote")
	copyIn(s.ca, "ca.pem")
	address, _, _ := strings.Cut(reg.ref["1"], "/")
	config := fmt.Sprintf(`{"service": %q, "release_keys": [%q], "state_dir": "%[3]s/state", "run_dir": "%[6]s",
		"container_prefix": "%[4]s-", "allow": {"images": ["%[5]s/%[4]s/"], "docker_socket": true,
		"capabilities": ["CHOWN"], "binds": [{"path": "%[6]s/host"}]}}`, s.URL, s.pub, dir, run, address, runDir)
	out, err := command(t, config, "docker", "run", "--rm", "-i", "--name", run+"-setup", "-v", dir+":"+dir, "busybox:1.37",
		"sh", "-c", "mkdir -p "+dir+"/etc && cat > "+dir+"/etc/config.json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	docker(t, "start", ctl)

	zygote := func(args ...string) (string, error) {
		return tryDocker(t, append([]string{"exec", ctl, "/htc-zygote", args[0], "-config", dir + "/etc/config.json"}, args[1:]...)...)
	}
	container := func() string {
		id, _ := tryDocker(t, "ps", "-q", "--no-trunc", "--filter", "name=^"+app+"$")
		return id
	}
	inApp := func(cmd ...string) string {
		t.Helper()
		return docker(t, append([]string{"exec", app}, cmd...)...)
	}
	version := func() string { v, _ := tryDocker(t, "exec", app, "printenv", "VERSION"); return v }
	job := func() string { return docker(t, "run", "-d", "--label", run+"-job=1", "busybox:1.37", "sleep", "3600") }
	exists := func(id string) bool { _, err := tryDocker(t, "inspect", id); return err == nil }
	status := func() api.Status {
		if st := s.Status(); st != nil {
			return *st
		}
		return api.Status{}
	}
	settled := func(g string) func() bool {
		return func() bool { st := status(); return st.Generation == g && st.Refused == "" }
	}
	def := "1"
	rel := func(version string) *release.Release {
		return &release.Release{
			Format: release.Format, Name: "test", Version: version,
			Variables: map[string]release.Variable{"cores": {Type: "int", Default: &def}, "who": {Type: "string", Default: &def}},
			Networks:  []release.Network{{Name: run + "-jobs", Driver: "bridge"}},
			Components: []release.Component{{
				Name: "app", Image: reg.ref[version], Network: run + "-jobs", Env: map[string]string{"WHO": "{{who}}"},
				CapAdd: []string{"CHOWN"}, DockerSocket: true, JobLabel: run + "-job", ShmSizeMB: 8, PidsLimit: 100, Tmpfs: []string{"/scratch:size=1m"},
				Mounts: []release.Mount{
					{Type: "bind", Source: runDir + "/host", Target: "/host", ReadOnly: true},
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
	want := func(r *release.Release, values map[string]string) string {
		t.Helper()
		return s.Want(api.Desired{Release: s.signed(t, r), Values: values})
	}

	// Things of the owner's, which nothing may touch.
	owner := docker(t, "run", "-d", "--name", run+"-owner", "--label", "theirs=1", "-v", run+"-theirs:/data", "busybox:1.37", "sleep", "7200")

	// Enroll.
	s.PoolTokens(func() *api.PoolToken { return &api.PoolToken{Token: "pool-secret", Expires: time.Now().Add(time.Hour)} })
	g := want(rel("1"), nil)
	eventually(t, "answer from the agent", time.Minute, func() bool { out, _ := zygote("status"); return strings.Contains(out, "Not enrolled yet") })
	enroll(t, s, exec.CommandContext(t.Context(), "docker", "exec", ctl, "/htc-zygote", "enroll", "-config", dir+"/etc/config.json"))

	// Run.
	eventually(t, "version 1", 2*time.Minute, func() bool { return version() == "1" })
	var d struct {
		HostConfig struct {
			CgroupParent, NetworkMode string
			CapDrop, CapAdd           []string
			SecurityOpt               []string
			RestartPolicy             struct{ Name string }
			PidsLimit, ShmSize        int64
		}
	}
	if err := json.Unmarshal([]byte(docker(t, "inspect", "--format", "{{json .}}", app)), &d); err != nil {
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
		"cat /host/owner":                             "OwnerPaused = False",
		"echo $WHO":                                   "1",
		"test -S /var/run/docker.sock && echo there":  "there",
		"touch /config/x 2>/dev/null || echo refused": "refused",
		"touch /token/x 2>/dev/null || echo refused":  "refused",
		"touch /data/x /scratch/x && echo written":    "written",
		"grep NoNewPrivs /proc/self/status":           "NoNewPrivs:\t1",
		"grep CapEff /proc/self/status":               "CapEff:\t0000000000000001",
	} {
		if got := inApp("sh", "-c", cmd); got != want {
			t.Errorf("%s: got %q, want %q", cmd, got, want)
		}
	}
	eventually(t, "version 1 in effect", 2*time.Minute, settled(g))
	if out, err := zygote("status"); err != nil || !strings.Contains(out, "Running test 1.") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := zygote("logs", "app"); err != nil || !strings.Contains(out, "serving") {
		t.Errorf("%v\n%s", err, out)
	}

	// Reload.
	first, j := container(), job()
	g = want(rel("1"), map[string]string{"cores": "4"})
	eventually(t, "new setting in effect", 2*time.Minute, settled(g))
	if got := inApp("cat", "/tmp/reloads"); got != "CORES = 4" || container() != first {
		t.Errorf("reloaded %q, same container %t", got, container() == first)
	}

	// The agent crashes: the component and its job do not notice.
	docker(t, "kill", ctl)
	docker(t, "start", ctl)
	time.Sleep(5 * time.Second) // time to do wrong
	if container() != first || !exists(j) {
		t.Error("a crash of the agent was noticed")
	}

	// The component crashes: its job goes, and it comes back.
	docker(t, "kill", first)
	eventually(t, "orphan removed", 5*time.Second, func() bool { return !exists(j) })
	eventually(t, "version 1 again", time.Minute, func() bool { return version() == "1" })

	// Both crash.
	j = job()
	docker(t, "kill", ctl)
	docker(t, "kill", app)
	if !exists(j) {
		t.Error("the job was expected to survive its launcher")
	}
	docker(t, "start", ctl)
	eventually(t, "orphan removed", 10*time.Second, func() bool { return !exists(j) })
	eventually(t, "version 1 again", time.Minute, func() bool { return version() == "1" })

	// Upgrade.
	docker(t, "exec", ctl, "touch", runDir+"/host/busy")
	old := container()
	g = want(rel("2"), nil)
	eventually(t, "draining", time.Minute, func() bool { _, err := tryDocker(t, "exec", app, "test", "-e", "/tmp/drained"); return err == nil })
	time.Sleep(10 * time.Second) // time to do wrong
	if container() != old {
		t.Error("replaced before it was idle")
	}
	docker(t, "exec", ctl, "rm", runDir+"/host/busy")
	eventually(t, "version 2", time.Minute, func() bool { return version() == "2" })
	eventually(t, "version 2 in effect", 2*time.Minute, settled(g))
	eventually(t, "old image removed", 10*time.Second, func() bool { return !exists(reg.ref["1"]) })

	// Rollback.
	want(rel("bad"), nil)
	eventually(t, "rollback", 2*time.Minute, func() bool { return status().RolledBack && version() == "2" })
	if st := status(); !strings.Contains(st.Refused, "exited with status 7: bad setting") {
		t.Errorf("refused: %s", st.Refused)
	}

	// Outside the policy.
	r := rel("2")
	r.Components[0].HostPID = true
	want(r, nil)
	eventually(t, "refusal", time.Minute, func() bool { return strings.Contains(status().Refused, "processes is not allowed") })
	if version() != "2" {
		t.Error("a refused release stopped what was running")
	}

	// Pause.
	j = job()
	docker(t, "exec", ctl, "touch", runDir+"/host/busy")
	if out, err := zygote("pause"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := inApp("cat", "/host/owner"); got != "OwnerPaused = True" {
		t.Errorf("owner file: %s", got)
	}
	eventually(t, "pause", 75*time.Second, func() bool { return container() == "" && !exists(j) })
	docker(t, "kill", ctl)
	docker(t, "start", ctl)
	eventually(t, "report of the pause", 30*time.Second, func() bool { return status().OwnerPaused })
	if container() != "" {
		t.Error("the pause did not survive")
	}
	if out, err := zygote("resume"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	eventually(t, "version 2 again", time.Minute, func() bool { return version() == "2" })

	// Revoke.
	j = job()
	s.Revoke(true)
	eventually(t, "end after revocation", 30*time.Second, func() bool { return container() == "" && !exists(j) })
	if out, _ := tryDocker(t, "exec", ctl, "grep", "-r", "pool-secret", dir, runDir); out != "" {
		t.Errorf("the pool token is still there: %s", out)
	}
	s.Revoke(false)

	// Remove.
	if out, err := zygote("remove", "-yes", "-keep-settings"); err != nil {
		t.Logf("remove ended with the agent: %v\n%s", err, out) // the agent was the container's main process
	}
	eventually(t, "network removed", time.Minute, func() bool { return !exists(run + "-jobs") })
	if docker(t, "inspect", "--format", "{{.State.Running}}", owner) != "true" || !exists(run+"-theirs") {
		t.Error("the owner's container or volume was touched")
	}
}

var codeRE = regexp.MustCompile(`CODE-\d+`)

// enroll runs the command and approves the code it shows.
func enroll(t *testing.T, s *service, cmd *exec.Cmd) {
	t.Helper()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	approved := false
	for lines := bufio.NewScanner(stdout); lines.Scan(); {
		text.WriteString(lines.Text() + "\n")
		if code := codeRE.FindString(lines.Text()); code != "" && !approved {
			approved = true
			if err := s.Decide(code, true); err != nil {
				t.Error(err)
			}
		}
	}
	err = cmd.Wait()
	t.Logf("shown at the terminal:\n%s", text.String())
	if err != nil || !strings.Contains(text.String(), "This machine is enrolled.") {
		t.Fatalf("not enrolled: %v", err)
	}
}
