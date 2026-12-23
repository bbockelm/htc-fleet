//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

const (
	program     = "/usr/local/lib/htc-zygote/htc-zygote"
	hostImage   = "zyg-host-test"
	machineCA   = "/usr/local/share/ca-certificates/zyg.crt"
	machineConf = "/etc/htc-zygote/config.json"
)

// machine is a container that acts as a whole machine, with its own systemd
// and Docker.
type machine struct {
	t    *testing.T
	name string

	mu  sync.Mutex
	ran []ran // the last commands run in it, for when the test fails
}

type ran struct {
	text  string
	times int
}

const keepRan = 15

func newMachine(t *testing.T, s *service) *machine {
	t.Helper()
	m := &machine{t: t, name: run + "-host-" + randomHex(2)}
	dockerWithin(t, buildLimit, "build", "-q", "-t", hostImage, "-f", "Dockerfile.host", ".")
	docker(t, append(append([]string{"run", "-d", "--privileged", "--name", m.name, "--network", run}, addHost(t, run)...),
		"--tmpfs", "/run", "--tmpfs", "/run/lock", "--tmpfs", "/tmp", hostImage)...)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(m.diagnosis())
		}
		_, _ = tryDocker(t, "rm", "-fv", m.name)
	})
	// Until then, /tmp and others are still being set up.
	eventually(t, "end of the boot", func() bool {
		out, _ := m.try("systemctl is-system-running")
		return out == "running" || out == "degraded"
	})
	putFile(t, m.name, machineCA, s.ca, "644")
	putFile(t, m.name, "/etc/docker/daemon.json", []byte(`{"insecure-registries": ["`+run+`-registry:5000"]}`), "644")
	m.sh("update-ca-certificates && systemctl restart docker")
	eventually(t, "Docker in the machine", func() bool { _, err := m.try("docker info"); return err == nil })
	// Its own Docker has made its bridges by now.
	if out, err := m.try("curl -sS -o /dev/null -m 20 " + s.URL + "/"); err != nil {
		t.Fatalf("the machine cannot reach the test service at %s: %v\n%s", s.URL, err, out)
	}
	return m
}

func (m *machine) try(script string) (string, error) {
	out, err := tryDocker(m.t, "exec", m.name, "sh", "-c", script)
	m.record("$ "+script, out, err)
	return out, err
}

// record keeps what ran in the machine and the end of what it wrote.
func (m *machine) record(what, out string, err error) {
	if err != nil {
		what += "\n[" + err.Error() + "]"
	}
	if out != "" {
		what += "\n" + lastLines(out, 20)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := len(m.ran); n > 0 && m.ran[n-1].text == what {
		m.ran[n-1].times++
		return
	}
	m.ran = append(m.ran, ran{what, 1})
	if len(m.ran) > keepRan {
		m.ran = m.ran[1:]
	}
}

// diagnosis describes the machine, for a test that failed.
func (m *machine) diagnosis() string {
	var b strings.Builder
	for _, c := range []struct{ title, script string }{
		{"systemd", "systemctl is-system-running; systemctl --failed --no-legend --no-pager"},
		{"journalctl -u htc-zygote", "journalctl --no-pager -n 150 -u htc-zygote"},
		{"docker ps -a", "docker ps -a"},
		{"the service's name and the machine's addresses", "getent hosts " + serviceHost + "; hostname -I"},
		{"AppArmor denials", `dmesg 2>&1 | grep 'apparmor="DENIED"' | tail -10 || true`},
	} {
		out, err := runDocker(m.t, lookLimit, "", "exec", m.name, "sh", "-c", c.script)
		if err != nil {
			out += "\n[" + err.Error() + "]"
		}
		fmt.Fprintf(&b, "--- %s in %s:\n%s\n", c.title, m.name, out)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	fmt.Fprintf(&b, "--- the last %d commands that the test ran in it:\n", len(m.ran))
	for _, r := range m.ran {
		if r.times > 1 {
			fmt.Fprintf(&b, "(%d times) ", r.times)
		}
		b.WriteString(r.text + "\n")
	}
	return b.String()
}

func (m *machine) sh(script string) string {
	m.t.Helper()
	out, err := m.try(script)
	if err != nil {
		m.t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return out
}

func (m *machine) container() string {
	return m.sh("docker ps -q --no-trunc --filter name=^htc-app$")
}

func (m *machine) job(ref string) string {
	m.t.Helper()
	return m.sh("docker run -d --label test-job=1 " + ref + " sleep 36000")
}

func (m *machine) runs(id string) bool {
	out, err := m.try("docker inspect --format '{{.State.Running}}' " + id)
	return err == nil && out == "true"
}

// installer returns the docker arguments that run the installer as the
// machine's owner would, at a terminal if tty is set.
func (m *machine) installer(s *service, tty bool) []string {
	args := []string{"exec", "-u", "owner"}
	if tty {
		args = append(args, "-t")
	}
	return append(args, m.name, "sh", "-c", "curl -fsSL "+s.URL+"/install.sh | sh")
}

// install runs the installer where nobody can answer it.
func (m *machine) install(s *service) (string, error) {
	out, err := tryDocker(m.t, m.installer(s, false)...)
	m.record("the installer", out, err)
	return out, err
}

func hostRelease(ref string) *release.Release {
	def := "1"
	return &release.Release{
		Format: release.Format, Name: "test", Version: "1", Networks: []release.Network{{Name: "jobs", Driver: "bridge"}},
		Variables: map[string]release.Variable{"cores": {Type: "int", Default: &def}},
		Components: []release.Component{{
			Name: "app", Image: ref, Network: "jobs", JobLabel: "test-job", DockerSocket: true, WritableCgroup: true,
			Seccomp: `{"defaultAction":"SCMP_ACT_ALLOW","syscalls":[{"names":["mknod","mknodat"],"action":"SCMP_ACT_ERRNO"}]}`,
			Mounts: []release.Mount{
				{Type: "bind", Source: "/run/htc-zygote/host", Target: "/host", ReadOnly: true},
				{Type: "bind", Source: "/sys/fs/cgroup/htc.slice", Target: "/slice", ReadOnly: true},
				{Type: "bind", Source: "/srv/new/dir", Target: "/new", Create: true},
				{Type: "bind", Source: "/srv/missing", Target: "/missing", Optional: true},
				{Type: "volume", Source: "scratch", Target: "/data"},
			},
			ConfigDir: "/config", Reload: []string{"reload"}, Files: []release.File{{Path: "app.conf", Template: "CORES = {{cores}}\n", Reload: true}},
			Drain: []string{"drain"}, Idle: []string{"idle"}, DrainLimitSeconds: 600,
		}},
	}
}

func TestHost(t *testing.T) {
	s := newService(t)
	reg := newRegistry(t)
	m := newMachine(t, s)
	ref := reg.at(reg.inside, "1")
	v1, v2, v3 := build(t, "v1", goarch), build(t, "v2", goarch), build(t, "v3", goarch)
	status := func() api.Status {
		if st := s.Status(); st != nil {
			return *st
		}
		return api.Status{}
	}
	settings := fmt.Sprintf(`{"service": %q, "release_keys": [%q], "allow": {"images": ["%s-registry:5000/"], "docker_socket": true,
		"writable_cgroups": true, "custom_profiles": true, "binds": [{"path": "/run/htc-zygote/host"}, {"path": "/sys/fs/cgroup/htc.slice"}, {"path": "/srv", "writable": true}]}}`,
		s.URL, s.pub, run)

	// A damaged download changes nothing.
	s.offerInstaller(t, v2, sum(v1))
	if out, err := m.install(s); err == nil || !strings.Contains(out, "nothing was installed") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out := m.sh("ls -d /usr/local/lib/htc-zygote /usr/local/sbin/htc-zygote /etc/htc-zygote 2>/dev/null || true"); out != "" {
		t.Errorf("left %s", out)
	}

	// Install, keeping settings that are there.
	putFile(t, m.name, machineConf, []byte(settings), "644")
	s.offerInstaller(t, v1, sum(v1))
	app := api.Desired{Release: s.signed(t, hostRelease(ref))}
	s.Want(app)
	enroll(t, s, m.installer(s, true)...)
	if got := m.sh("cat " + machineConf); got != settings {
		t.Errorf("the settings changed: %s", got)
	}
	if out, err := m.try("systemd-analyze verify /etc/systemd/system/htc-zygote.service /etc/systemd/system/htc.slice 2>&1 | grep -i htc"); err == nil {
		t.Errorf("the units have problems: %s", out)
	}
	t.Log(m.sh("systemd-analyze security --no-pager htc-zygote | tail -1"))
	eventually(t, "component", func() bool { return m.container() != "" })
	first := m.container()
	if out := m.sh("cat /sys/fs/cgroup/htc.slice/cpu.weight; ls -d /sys/fs/cgroup/htc.slice/docker-" + first + ".scope"); !strings.HasPrefix(out, "10\n") {
		t.Errorf("slice: %s", out)
	}
	if out, err := m.try(`docker exec htc-app sh -c 'mkdir /sys/fs/cgroup/job && ! mknod /tmp/x p && touch /new/x && ! test -e /missing && test -e /slice/cpu.weight'`); err != nil {
		t.Errorf("in the component: %v\n%s", err, out)
	}
	eventually(t, "release in effect", func() bool { return status().Generation != "" })
	// Of /proc/sys and /sys, the agent may write AppArmor's files alone.
	if out, err := m.try(`nsenter -t "$(systemctl show -p MainPID --value htc-zygote)" -m sh -c '` +
		`ok=0; ` +
		`test -w /proc/sys/vm/swappiness && { echo "/proc/sys is writable"; ok=1; }; ` +
		`test -w /sys/kernel/mm && { echo "/sys/kernel/mm is writable"; ok=1; }; ` +
		`test -d /sys/kernel/security && ! test -w /sys/kernel/security && { echo "/sys/kernel/security is not writable"; ok=1; }; ` +
		`grep -E " /(proc/sys|sys|sys/kernel/security) " /proc/self/mountinfo; exit $ok'`); err != nil {
		t.Errorf("what the agent may write: %v\n%s", err, out)
	}
	if st := status(); st.SelfUpdate != api.SelfUpdateOn || st.Machine.Zygote != "v1" || st.UpdateError != "" {
		t.Errorf("status %+v", st)
	}
	t.Logf("status:\n%s", m.sh("htc-zygote status"))
	if out, err := tryDocker(t, "exec", "-u", "owner", m.name, "/usr/local/sbin/htc-zygote", "pause"); err == nil || !strings.Contains(out, "sudo") {
		t.Errorf("somebody other than root: %v\n%s", err, out)
	}

	job := m.job(ref)
	undisturbed := func(after string) {
		t.Helper()
		if m.container() != first || !m.runs(job) {
			t.Fatalf("%s: the component or its job did not survive", after)
		}
	}
	onDisk := func() string { out, _, _ := strings.Cut(m.sh("sha256sum "+program), " "); return out }
	reports := func(version string) func() bool {
		return func() bool { return status().Machine.Zygote == version }
	}

	m.sh("systemctl kill -s KILL htc-zygote")
	eventually(t, "restart after a crash", func() bool { _, err := m.try("htc-zygote status"); return err == nil })
	undisturbed("crash")
	m.sh("systemctl reload htc-zygote")
	time.Sleep(3 * time.Second) // time to do wrong
	undisturbed("reload")

	// The service sends a good update.
	offer := func(version string, epoch int, build []byte) {
		t.Helper()
		s.Offer("htc-zygote-linux-"+goarch, build)
		app.Update = s.update(t, version, epoch, build)
		s.Want(app)
	}
	// The unit is from another version, which the update rewrites once it
	// works.
	const unit = "/etc/systemd/system/htc-zygote.service"
	m.sh("printf '# from another version\\n' >> " + unit + " && systemctl daemon-reload")
	offer("v2", 2, v2)
	eventually(t, "update to v2", reports("v2"))
	undisturbed("update")
	if onDisk() != sum(v2) || status().UpdateError != "" {
		t.Errorf("status %+v", status())
	}
	eventually(t, "the unit rewritten", func() bool {
		_, err := m.try("! grep -q 'another version' " + unit)
		return err == nil && status().InstallProblem == ""
	})
	if out, err := m.try("systemctl show -p NeedDaemonReload --value htc-zygote"); err != nil || strings.TrimSpace(out) != "no" {
		t.Errorf("systemd has not read the unit again: %v %s", err, out)
	}

	// The service sends updates that are refused, or do not work.
	m.sh("mkdir -p /etc/systemd/system/htc-zygote.service.d && printf '[Service]\nTimeoutStartSec=15\n' > " +
		"/etc/systemd/system/htc-zygote.service.d/test.conf && systemctl daemon-reload")
	for _, c := range badUpdates(t, s, &app, offer, v1, v3) {
		c.offer()
		eventually(t, c.name+": report", func() bool {
			st := status()
			return st.Machine.Zygote == "v2" && strings.Contains(st.UpdateError, c.reason)
		})
		if onDisk() != sum(v2) {
			t.Fatalf("%s: v2 is not back", c.name)
		}
		undisturbed(c.name)
	}
	offer("v3", 2, v3)
	eventually(t, "update to v3", reports("v3"))
	undisturbed("update after failures")

	// The owner runs the installer again.
	app.Update = nil
	s.Want(app)
	s.offerInstaller(t, v2, sum(v2))
	out, err := m.install(s)
	if err != nil || !strings.Contains(out, "enrolled already") {
		t.Fatalf("%v\n%s", err, out)
	}
	eventually(t, "v2 again", reports("v2"))
	undisturbed("installer")
	if got := m.sh("cat " + machineConf); got != settings {
		t.Errorf("the settings changed: %s", got)
	}

	// A reboot while the service is down.
	s.setDown(true)
	docker(t, "restart", "-t", "90", m.name)
	eventually(t, "Docker after a reboot", func() bool { _, err := m.try("docker info"); return err == nil })
	eventually(t, "component after a reboot", func() bool { return m.container() != "" })
	if m.container() == first || m.runs(job) {
		t.Error("that was no reboot")
	}
	s.setDown(false)

	m.checkStops(t, s, ref)
	m.checkRemove(t)
}

type badUpdate struct {
	name   string
	offer  func()
	reason string // what the report says
}

// badUpdates needs v2 to be running, with epoch 2.
func badUpdates(t *testing.T, s *service, app *api.Desired, offer func(version string, epoch int, build []byte), v1, v3 []byte) []badUpdate {
	t.Helper()
	stranger := newService(t)
	return []badUpdate{
		{"exits at once", func() { offer("v3", 2, []byte("#!/bin/sh\nexit 1\n")) }, "does not run on this machine"},
		{"exits as a service", func() { offer("v3-exit", 2, []byte("#!/bin/sh\n[ \"$1\" = version ]\n")) }, "v3-exit did not work: it did not start"},
		{"hangs", func() { offer("v3-hang", 2, []byte("#!/bin/sh\n[ \"$1\" = version ] || sleep 100000\n")) }, "v3-hang did not work: it did not start"},
		{"another architecture", func() { offer("v3-arch", 2, build(t, "v3", "loong64")) }, "v3-arch did not work: it does not run on this machine"},
		{"wrong sum", func() { offer("v3", 2, v3); s.Offer("htc-zygote-linux-"+goarch, v1) }, "not what was signed"},
		{"unknown key", func() { offer("v3", 2, v3); app.Update = stranger.update(t, "v3", 2, v3); s.Want(*app) }, "not signed by a trusted key"},
		{"old epoch", func() { offer("v1", 1, v1) }, "withdrawn"},
	}
}

// checkStops checks every way in which the owner can stop all work.
func (m *machine) checkStops(t *testing.T, s *service, ref string) {
	t.Helper()
	// Pause works with the agent dead, and stop stops everything.
	job := m.job(ref)
	m.sh("systemctl stop htc-zygote")
	if m.container() != "" || m.runs(job) {
		t.Error("something ran on after the service was stopped")
	}
	if events := s.events(t); !strings.HasPrefix(events[len(events)-1], "agent.stopped") {
		t.Errorf("the last that the service heard is %s", events[len(events)-1])
	}
	m.sh("systemctl start htc-zygote")
	eventually(t, "component", func() bool { return m.container() != "" })
	job = m.job(ref)
	m.sh("systemctl kill -s KILL htc-zygote; systemctl stop htc-zygote; docker ps -q | grep -q . && SUDO_UID=1234 htc-zygote pause")
	if m.container() != "" || m.runs(job) {
		t.Error("something ran on after a pause without the agent")
	}
	m.sh("systemctl start htc-zygote && htc-zygote resume")
	eventually(t, "component", func() bool { return m.container() != "" })
	eventually(t, "record of the pause", func() bool { return count(s.events(t), "owner.paused host uid:1234") == 1 })

	// Settings that others can write stop everything.
	job = m.job(ref)
	m.sh("chmod 666 " + machineConf + " && systemctl kill -s KILL htc-zygote")
	eventually(t, "stop because of unsafe settings", func() bool { return m.container() == "" && !m.runs(job) })
	m.sh("chmod 644 " + machineConf)
	eventually(t, "component", func() bool { return m.container() != "" })
	eventually(t, "record of the settings", func() bool { return count(s.events(t), "config.refused") == 1 })
}

func (m *machine) checkRemove(t *testing.T) {
	t.Helper()
	m.sh("htc-zygote remove -yes")
	for what, script := range map[string]string{
		"containers": "docker ps -aq", "volumes": "docker volume ls -q", "images": "docker images -aq",
		"networks": "docker network ls -q --filter type=custom",
		"files":    "rm -r /etc/systemd/system/htc-zygote.service.d; find / -xdev -path /proc -prune -o -name '*htc*' -print 2>/dev/null; ls -d /run/htc-zygote 2>/dev/null || true",
	} {
		if out := m.sh(script); out != "" {
			t.Errorf("remove left %s: %s", what, out)
		}
	}
}

// A package owns the program, so it neither updates itself nor lets the
// installer in.
func TestPackage(t *testing.T) {
	s := newService(t)
	docker(t, "network", "create", run)
	t.Cleanup(func() { _, _ = tryDocker(t, "network", "rm", run) })
	m := newMachine(t, s)
	v1, v2 := build(t, "v1", goarch), build(t, "v2", goarch)
	putFile(t, m.name, "/pkg/usr/sbin/htc-zygote", v1, "755")
	putFile(t, m.name, "/pkg/DEBIAN/control", []byte("Package: htc-zygote\nVersion: 1\nArchitecture: "+goarch+
		"\nMaintainer: test <test@example.org>\nDescription: test\n"), "644")
	m.sh("/pkg/usr/sbin/htc-zygote package-files /pkg && dpkg-deb --build /pkg /pkg.deb && dpkg -i /pkg.deb")
	putFile(t, m.name, "/keys", []byte(s.pub+"\n"), "644")
	m.sh("htc-zygote install -service " + s.URL + " -release-keys /keys")
	// The settings are kept with the state, and copied for older versions.
	if out, err := m.try("cmp " + machineConf + " /var/lib/htc-zygote/settings.json"); err != nil {
		t.Errorf("the copy of the settings: %v %s", err, out)
	}
	if out, err := m.try("ls /usr/local/lib/htc-zygote /usr/local/sbin/htc-zygote /etc/systemd/system/htc*"); err == nil {
		t.Errorf("files beside the package's: %s", out)
	}
	enroll(t, s, "exec", m.name, "htc-zygote", "enroll")
	s.offerInstaller(t, v2, sum(v2))
	g := s.Want(api.Desired{Update: s.update(t, "v2", 2, v2)})
	eventually(t, "report", func() bool { st := s.Status(); return st != nil && st.Generation == g })
	time.Sleep(10 * time.Second) // time to do wrong
	if st := s.Status(); st.SelfUpdate != api.SelfUpdatePackage || st.UpdateError != "" || st.Machine.Zygote != "v1" {
		t.Errorf("status %+v", st)
	}
	out, err := m.install(s)
	if err == nil || !strings.Contains(out, "installed as a package") {
		t.Errorf("the installer: %v\n%s", err, out)
	}
	if got, _, _ := strings.Cut(m.sh("sha256sum /usr/sbin/htc-zygote"), " "); got != sum(v1) {
		t.Error("the packaged program changed")
	}

	// An upgrade of the package.
	putFile(t, m.name, "/pkg/usr/sbin/htc-zygote", v2, "755")
	m.sh("sed -i 's/^Version: 1/Version: 2/' /pkg/DEBIAN/control && dpkg-deb --build /pkg /pkg.deb && dpkg -i /pkg.deb")
	m.sh("systemctl daemon-reload && systemctl reload htc-zygote")
	eventually(t, "report from the new package", func() bool { return s.Status().Machine.Zygote == "v2" })
	m.sh("htc-zygote remove -yes && dpkg -r htc-zygote")
	if out := m.sh("ls -d /etc/htc-zygote /var/lib/htc-zygote /usr/lib/systemd/system/htc* 2>/dev/null || true"); out != "" {
		t.Errorf("left %s", out)
	}
}
